# Tests

## Running them

Everything runs in Docker, the same way locally and in CI (the *Test and
release* workflow, `.github/workflows/ci.yml`). From the repository root:

```bash
# make check: gofmt check, go vet, all unit tests with -race
docker compose -f build/docker/compose.test.yaml run --rm test

# One part of the unit tests, as CI runs them at once: part 1 is the
# control plane's server packages, the others share the rest
docker compose -f build/docker/compose.test.yaml run --rm test \
  make test-part PART=2 PARTS=4

# The FUSE mount and SMB through real Samba: root, /dev/fuse, CAP_SYS_ADMIN
docker compose -f build/docker/compose.test.yaml run --rm shares

# The web application: type-check, vitest, production build
docker compose -f build/docker/compose.test.yaml run --rm web

# The whole NAS end to end (HTTP API, WebDAV, SFTP, restart)
docker compose -f build/docker/compose.test.yaml run --rm test \
  go test -race -count=1 -v -run NASEndToEnd ./src/cmd/tritond/

# Disks over NVMe/TCP with Linux's own client (ADR-0056): privileged, and
# nvme-tcp loaded in the Docker host's kernel first; they skip without it,
# or fail with SKIPS=fail, as in CI:
#   docker run --rm --privileged -v /lib/modules:/lib/modules:ro alpine modprobe nvme-tcp
docker compose -f build/docker/compose.test.yaml run --rm disks

# The vfs tests again, every file with the write log (ADR-0054); in make check
docker compose -f build/docker/compose.test.yaml run --rm test make test-writelog

# Layer 1 only, verbose
docker compose -f build/docker/compose.test.yaml run --rm test \
  go test -race -count=1 -v ./src/internal/blockstore/...

# One test or a pattern
docker compose -f build/docker/compose.test.yaml run --rm test \
  go test -race -count=1 -v -run Milestone ./src/internal/blockstore/stack/

# Coverage per package
docker compose -f build/docker/compose.test.yaml run --rm test \
  go test -count=1 -cover ./src/internal/blockstore/...

# Fuzz the Reed-Solomon codec for 30 seconds
docker compose -f build/docker/compose.test.yaml run --rm test \
  go test -run '^$' -fuzz FuzzRSRoundTrip -fuzztime 30s ./src/internal/blockstore/redundancy/
```

The first run builds the image and downloads modules (a minute or two); after
that the source is bind-mounted and caches live in Docker volumes, so reruns
take seconds. With make available, `make docker-test` is the first command.

With a local Go 1.26+ toolchain the `go test` commands work directly. On
Windows, `-race` needs cgo and a C compiler, so drop it there or use Docker.

## The end-to-end bench

`test/e2e/` tests TritonDrive as people use it, from outside: a TritonDrive
container built from the checkout, cloudsim's simulated cloud accounts (S3,
Google Drive with Google's sign-in, OneDrive with Microsoft's, disks;
conditions, outages and data
faults on demand), and real clients over every protocol, in a Go module of
its own that never imports TritonDrive's code. `make e2e-smoke` (or
`sh test/e2e/run.sh`) runs it and writes a report to `test/e2e/reports/`.
`make e2e-files` writes and changes files over one protocol and reads them,
every byte, over the others. `make e2e-speed` measures: large and small files through every client,
cold and warm, under cloud profiles, fio, browsing,
and many clients at once, under two hours (`E2E_SCALE=0.05` for a
quick run); `test/e2e/baselines/` keeps a run's figures.
`make e2e-pool` fills four Drive accounts and checks rebalancing and the
daily limits: after adding an account, after an account grows, pausing at
a day's limit, and automatic rebalancing, in about five minutes.
`make e2e-conformance` runs TritonDrive's S3, Drive and OneDrive drivers against
cloudsim: `backendtest`, and the error each fault becomes (`TestCloudsim`,
which skips without `TD_CLOUDSIM`). Its [README](e2e/README.md) says what
runs and how, and its [PLAN](e2e/PLAN.md) what comes next.

`src/internal/e2e` is different: in-process tests that span layers, run with
the Go tests above. `test/integration/` is kept for tests that need Docker
but no bench (`make test-integration`); it has none yet.

## Layer 1 test map

| Package | What it proves |
| --- | --- |
| `blockstore` | Block ids, range arithmetic, the profile context. |
| `blockstore/blockstoretest` | The contract suite every BlockStore runs: round trips, idempotency, rejection of bad input, ranges, deletes, cancellation, concurrency. |
| `backend` | The provider registry, and the retry wrapper: backoff, jitter, retry-after hints, no replayed listings. The limit on uploads at once (ADR-0069): four at first, growing to the most, one halving for a rush, a refused upload's retry first, never below one, an upload cancelled while waiting; connections of an account's own, HTTP/1.1 to a server offering HTTP/2. Uploads a second (ADR-0070): no pace before a refusal, then half what was taken in the second before, starts spaced by it, a quarter more after a second's worth, a provider's wait holding every upload, no pace past the most. |
| `backend/backendtest` | The contract suite every provider driver must pass. |
| `backend/memory` | The mock provider passes the contract (directly, through the registry and through the retry wrapper), and each fault it can inject, including capacity and foreign usage, behaves as documented; a download line shared between providers (`Link`) carries transfers one after another and gives up with its context. |
| `redundancy` | Profile validation; self-describing shard names; every erasure combination up to parity; placement across failure domains, weighted by free space, honouring quotas and provider limits, "no space" when full; degraded and failed writes; reads surviving every loss pattern; corruption detection; range reads fetching only what they need; repair, light/deep/resumable/rate-limited scrub; orphan sweeping that never touches another pool; drain, rebalance, migrate; status and free-space arithmetic; rebuilding placements from a listing, including corrupt shards found by search; SQLite placement persistence and snapshots; packs of small blocks (ADR-0022): one object per shard for many blocks, pieces read whole and in ranges, verified and rebuilt from a damaged pack, failed packs leaving nothing, deletes retiring packs and the grace before purging, compaction (also while deleting), drain; `placementtest` pack cases in both drivers; a pack's neighbours (ADR-0023): the second miss within the window reads the pack whole and hands up its live pieces, misses far apart and plain blocks do not, the window off, a damaged pack rebuilt, the memory of recent packs bounded. Changing a volume (ADR-0052): migrations keep the old shards as former shards until `PurgeFormer`, the sweeper leaving them; `MigrateBlocks` re-encodes plain blocks and whole packs, moves pieces into new packs keeping other volumes', reports bytes as it goes and stops at daily limits; `Share` counts what is under a profile already; `placementtest` former-shard cases in both drivers. |
| `pool` | Superblocks survive lost and corrupt copies and need a majority to write; metadata snapshots restore through an offline backend and a rotten chunk; failed snapshots clean up; pool discovery; the pool's copy of the key slots, written to a majority (ADR-0044). |
| `internal/ratelimit` | The token bucket used to pace scrubs. |
| `cache` | Hits, misses, verification and refetch of damaged copies, segmented-LRU eviction and scan resistance, write-through, write-back with backpressure and retries, delete racing an upload, crash recovery from the index and files; small blocks journalled and uploaded in packs by profile, target and linger, Flush, retries, a restart with blocks waiting, deletes before and during a pack's upload; fetching ahead (ADR-0023): neighbours kept clean and verified, never waiting on a locked one, two reads of one pack at once, kept blocks after a restart; prefetching skipping cached and busy blocks, the limit, a read waiting for the fetch instead of repeating it, cancellation and Close, blocks evicted unread counted. |
| `stack` | The whole pool through the provider registry, including the project milestone (**write, destroy a backend, read back byte-identical**, then restore full redundancy) and **import on new hardware from the cloud alone**: with and without a snapshot, with a provider lost, with two pools on the same accounts. Plus create/open rules, snapshot retention, the maintenance runner doing every task, a full pool, drain-then-remove, write-back through an outage and restart, and a randomised soak with injected faults; snapshots waiting for packs and an import with the cache lost, packed blocks surviving a destroyed provider, maintenance compacting and purging packs. The journal (ADR-0066): changes made after the last snapshot back on a new node with no scan, the node lost after each step of a batch, batches across snapshots and epochs. Saves (ADR-0067): a save returns only once its batch is up, saves share a batch, a save uploads its blocks at once, waits for the first snapshot, outlives its journal and ends with the stack; the journal cuts at once for a save, no sooner than its gap. The gap (ADR-0068): a second after refused uploads, doubling to five, then halving back after ten quiet seconds (`TestPaceBacksOff`), and a running journal slowed by a refusal (`TestRunJournalBacksOff`). |
| `sqlitedb` | The journal's capture: every kind of change -- cascades, `REPLACE`, triggers, tables without row ids, counters -- and random work replayed row for row from cuts taken at random points; other writers and schema changes break it. `watchtest` runs a database's whole conformance suite with capture on and replays it (systemstore, namespace, placements). |

## Layer 2 and cross-layer test map

| Package | What it proves |
| --- | --- |
| `crypto` | Every scenario in `docs/architecture/layer2.md`: round trips at every size boundary, every byte range, range reads fetching only needed frames, holes, tampering of every kind (frames, salts, swapped or foreign blocks, rollback, wrapped keys), the fallback to a verified whole-block read, copy-on-write against a model (and a fuzz target), fresh salts on every rewrite, truncation, pin hooks, profiles, failures, the data-key cache, KEK rotation, sealed blobs (and a fuzz target), metadata encoding (and a fuzz target), and a known-answer test freezing the format. Writes at once (ADR-0069): a write's blocks stored together, up to `ParallelPuts`; several writes the same as one after another, each block under its write's context; overlapping writes refused; a failure reporting the blocks stored. Block sizes (ADR-0071): 16 MiB by default, 4 MiB small; new files of either written, changed and read alike; sizes not whole frames refused; fetching ahead as many bytes for either. |
| `crypto/keys` | Local KEK wrap/unwrap and tampering, the key ring, mock KMS faults, KEK URIs and the registry. Key slots (ADR-0044): every kind opens its own, tampering, a reseal, the MAC, recovery key text; the keeper's first start, migration, an interrupted start, slot rules, adopting a pool's slots, a new master key made current and the old retired. |
| `e2e` | Layer 2 over the real Layer 1 stack: no plaintext anywhere below Layer 2, provider loss, a corrupt shard caught by Layer 2 and healed by Layer 1, a provider replaying old blocks, disaster recovery with sealed metadata and a key file, KEK rotation without touching data, copy-on-write with block lifetime, write-back during an outage, profiles, a full pool, sparse files, concurrency, production geometry, and a soak with faults; reads timed over slow providers, against bounds one-block-at-a-time reading cannot beat (`TestReadSpeedOverASlowProvider`, ADR-0023). |

Mutation check (Layer 2, November 2026): six deliberate bugs -- no fallback
to verified reads, nonce ignoring the frame index, salt reuse, unreported
removed blocks, no holes, frame index missing from the additional data --
were each caught by several tests.

Mutation check (fetching ahead, ADR-0023, November 2026): 38 deliberate bugs
across the cache, redundancy, Layer 2, `vfs`, the stack, the server's pool,
`keylock` and the memory provider's link, each run on a copy of a read-only
mount. 36 were caught by a test; the other two (`Prefetch` after `Close`, a
negative `PrefetchBlocks`) behave the same either way.

Mutation check (links and extended attributes, ADR-0024, November 2026): 57
deliberate bugs across the namespace driver, `vfs`, the FUSE mount, the
Samba configuration, NFS, SFTP, WebDAV and the API, each run on a copy of a
read-only mount (the FUSE and SMB ones in the `shares` image). 55 were
caught by a test; the other two behave the same either way: go-fuse sets a
node's type bits itself, and an SFTP stat reply carries no name.

Mutation check (owners and ACLs, ADR-0026, November 2026): 60 deliberate
bugs across the ACL model, the namespace driver and its triggers, `vfs`,
the FUSE mount, the Samba configuration, NFS, SFTP, WebDAV, the API, the
server and the system store's import. 59 were caught by a test -- two only
after `vfs.TestACLChecks` (a reader truncating) and `nfs.TestOwnersAndACLs`
(a write through another client's open file) were extended for them; the
other behaves the same either way: Samba 4.17 never rewrites the ACL of a
file the volume made with its inherited ACL, so the guard keeping inherited
marks is a safety net.

Mutation check (snapshots over every protocol, ADR-0029, November 2026):
23 deliberate bugs across the router, WebDAV, SFTP and NFS. 22 were caught
by a test -- one, NFS open files shared between a snapshot's copy and the
live file, only after `nfs.TestSnapshotsOverNFS` read a snapshot while the
live file held unstable writes (a changed size or time reopens a file
otherwise); the other behaves the same either way: x/net/webdav refuses a
COPY into a snapshot with 403 by itself.

Mutation check (NFSv4 read delegations and lock notices, ADR-0043,
December 2026): 40 deliberate bugs across the fork's grants, recalls,
holdoff, revocation and lock notices; `vfs`'s guards and lock signals;
the server's guards as the pool opens; the NFS adapter's object keys, its
sparing of the client making a change and its attributes read without the
open file's lock; and the daemon's switch. `server.TestGuardFiles` and
`tritond.TestNFSv4DelegationsServed` were written before the check, for
paths no test reached. 38 were caught -- four only after the tests were
extended for them: a grant that ignores a change made, or still being
made, while its OPEN ran (`nfsv4.TestDelegationRacesAChange` makes one from
the FS's delegation policy, between the OPEN's attributes and its grant),
a handle's truncate unguarded (`vfs.TestGuardFails` now truncates through
a handle its guard refuses; the commit's guard hid it), and the server not
stopping its guard when it closes (`nfs.TestNFSv4DelegationsGuard`). Two
survive: delegating to an open with write access, which the fork's other
check refuses all the same -- the file is open to write, by that OPEN;
and a client's wait for a lock kept after the lock is granted, which sends
one notice more, which the client ignores, until it lapses after a lease
time.

Mutation check (NFSv4.2 and 4.1, ADR-0031, November 2026): 48 deliberate
bugs across the fork's locks, leases, reclaims, share reservations,
writes, creates, SETATTR and extended attributes; the backend's change
attribute, pseudo-root, stale handles, read-only shares, creates,
truncation, extended attributes, ACLs, listings and snapshots; the lock
keeper's saving, restoring, grace period and release; the routing by
version, the port mapper and the daemon. All 48 were caught -- four only
after the tests were extended for them: OPEN truncating a file that is
there (Linux truncates with SETATTR, so `nfs.TestNFSv4Creates` makes such
an OPEN itself), locks held again at start (`TestNFSv4LeasesAndGrace`
kept one in-memory lock table across its restart; it now empties it, as
a restart does), and the daemon not keeping or not restoring NFSv4 locks
(`tritond.TestNFSv4LocksAcrossRestarts`). Three first failed to build
(unused variables, a self-assignment vet refuses) and were rewritten.

Mutation check (locks that last, NFS locks and changes told, ADR-0030,
November 2026): 38 deliberate bugs across the lock records and the server's
list, the system store, WebDAV's lock table, the port mapper, NLM and NSM,
the replay through the FUSE mount and its handlers, `vfs`'s change reports,
the API and the daemon. All 38 were caught -- four only after the tests
were extended for them: WebDAV saving the locks of one request (the test
counted records kept, not records written), an expired lock taken back
after a restart (`webdav.TestWebDAVLocksExpiredOrGone`), the port mapper
taking registrations from another machine (`TestPortmapper` now calls as
one), and a replay's answers given to any thread
(`fuse.TestReplayAnswersOnlyItsThread`; the window in which another caller
could meet them is one system call, too short for a mount test to hit).

Mutation check (locks and changes across protocols, ADR-0028, November
2026): 45 deliberate bugs across the lock manager, `vfs`'s checks and
change reports, the FUSE mount, the Samba configuration and run directory,
WebDAV, SFTP, NFS, the API, the server and the system store. 44 were caught
by a test -- several only after the tests were extended for them: an
owner's lock giving way, a waiting lock woken rather than found by looking
again, the mount's own writes inside its own lock, WebDAV's 423 for folder
deletes and moves, the server passing changes on, and Samba's share modes
across users (with `posix locking = yes` the lock table hides a closed lock
directory from byte-range locks). The other behaves the same either way:
NFS holds no locks, so its grants' protocol only labels its changes.

Mutation check (hard links, ADR-0025, November 2026): 29 deliberate bugs
across the namespace driver and its migration, `vfs`, the FUSE mount, NFS,
SFTP and the API. 28 were caught by a test -- one, a FUSE node resolved
outside its share, only after `fuse.TestMovedOutWhileOpen` was written for
it; the other behaves the same either way: SQLite kept the inode sequence
through the table rebuild, so the statement carrying it over is a guard.

## Providers

| Package | What it proves |
| --- | --- |
| `backend/folder` | The contract suite on a real directory; atomic writes; usage from the filesystem; listings walk only the prefix asked for. |
| `backend/s3` | The contract suite against an in-process S3 server (gofakes3); settings validation; error mapping. |
| `backend/gdrive` | The contract suite against a fake Drive API (simple and resumable uploads); the name cache healing; duplicate names; throttling with `Retry-After`; quota errors; usage; paging; revoked credentials; the OAuth sign-in exchange. Each account has connections of its own, HTTP/1.1 (ADR-0069). |
| `backend/onedrive` | The contract suite against a fake Graph API, with one-request uploads and with upload sessions; which objects go up how; object names that give their id back, case kept apart, spread evenly over the folders; folders made once, before the first upload, and again when gone; list pages; permanent deletes, and the recycle bin when they are refused; refresh tokens Microsoft replaces handed to `SaveSettings`, a failed save tried again with the next; error mapping, the refused client secret named; usage with the bin; requests that never answer; the sign-in exchange (ADR-0053). Each account has connections of its own (ADR-0069). |

## Layer 3 and Layer 4 test maps

Each scenario is listed against its test in
[layer3.md](../docs/architecture/layer3.md) and
[layer4.md](../docs/architecture/layer4.md).

| Package | What it proves |
| --- | --- |
| `vfs/acl` | The permission model (ADR-0026): entries in order, deny before allow, the owner's implicit rights, every inheritance flag and CREATOR OWNER, owner entries kept for their user, Samba's rewrite without inherited marks, the namespace's encoding and Samba's, decoded from bytes Samba 4.17 wrote. |
| `vfs/meta` | The namespace database: volumes, inodes, content commits with conflict detection and quotas, subtree deletes releasing blocks inside the transaction, renames with replacement and cycle checks, pins, discards, released blocks, portable copies; volume snapshots in every driver: views of earlier generations, the history and its references, deletion in any order, locks, restores, snapshots taken while writing; symbolic links and extended attributes (ADR-0024): stored, bounded, kept by snapshots and restores, changed concurrently without loss, upgraded from schema 1, the encoding refusing damaged bytes; hard links (ADR-0025): names removed one at a time and by folder, renames of one name, snapshots and restores keeping names together, linking while writing and snapshotting, link counts checked against the names after every case that checks references, upgrades from schema 4 with snapshot history and from an empty namespace. Owners and ACLs (ADR-0026): made with the inode, stored once and counted by triggers, removed with their last use, kept by snapshots and restores, changed while snapshots come and go; upgrades from schema 5. Every file version listed, and its content replaced in place for a rotation, refused when stale or naming other blocks (ADR-0044). Copies (ADR-0062): a folder's inodes made again over the same blocks in one transaction, references counted, in every driver. |
| `vfs` | Volumes, every namespace operation and error, file handles against a byte model, one-block rewrites, sparse files, open flags, concurrency, quotas, closing, aborting and committing ending a handle's fetching ahead, pool-full and store failures with retry, deleted-while-open, purge and reconcile; snapshot views through real encryption, restores (beside, in place, whole volume, nothing uploaded), the schedule over three days and in other time zones, locks; links never followed by path operations, `Resolve` against a table of links (relative, absolute, dangling, `..` after a link, chains, loops, out of the root), user.* attributes and their limits; hard links (Link, PathsOf, PathIn, renames and removal of one name, restores) — and after every test, that block bookkeeping, snapshots' included, matches what is stored. Permissions (ADR-0026): the rights every operation needs, no ACL letting everyone in, deny entries, the owner's implicit rights, inheritance, delete and delete-child, rename and link rights, chown's rules, a tree's ACLs replaced, snapshots read with their ACLs. Locks (ADR-0028): conflicts, giving way and splitting, waiting, expiry, other protocols refused for reads, writes, truncation, renames and deletes, folders, snapshots unlocked, concurrent lockers; change reports with their protocol. Guards (ADR-0043): every change made between its guards' call and done, naming the inodes it touches, a deleted volume guarding all, a change its guard refuses not made but a commit made. Master key rotation (ADR-0044): every version re-wrapped with no block stored, with writers throughout, a commit across the switch. Changing a volume (ADR-0052): a profile and a name changed, open volumes seeing both at once, new files under the new profile, the old name free; a locked private volume's blocks listed, snapshots' too. The trash (ADR-0060): deleted with where it was, who and when; restored, making folders, beside a taken name; deleted forever, emptied by age; held to rights and locks; none in a snapshot. Web uploads in pieces: offsets, a piece cut short kept, more than the size refused; put in place failing, replacing (the old file in the trash) or keeping both; idle ones swept. Search by name within rights. Copies (ADR-0062): blocks shared, numbered names, quotas, rights, out of a snapshot, after the write log settles; copies to another volume read and written again, stopped when asked. Thumbnails: PNG, GIF, BMP and JPEG in every EXIF orientation, sizes, transparency, kept and reused, read in a snapshot view, made new for a changed file, none for other files, rights; the sweep. Saves (ADR-0067): a sync, flush and close wait for the pool with the file free meanwhile, none for nothing new or a read-only handle; faster saves; a save giving up after its wait, and the next save waiting again; a commit that is not a save; saves on a shared handle; a folder's sync; an upload put in place waiting for its name. Block sizes (ADR-0071): new files of the engine's blocks, small ones when asked, a file keeping its blocks, a disk's pieces small; a handle buffering as many bytes whatever its blocks. |
| `adapter` | Share paths cannot escape their folder. Snapshot paths (ADR-0029) routed to a snapshot's read-only view, with the permissions files had then; unknown snapshots and those older than the share's folder refused. |
| `adapter/webdav` | Real HTTP requests: Basic auth, read-write and read-only shares, PUT/GET/range/MKCOL/MOVE/COPY/LOCK/DELETE, confinement; COPY sharing blocks (ADR-0062); links followed inside the share, those leading nowhere left out, DELETE and MOVE of the link itself; each hard link's name a file. ACLs held to for each user. Locks (ADR-0028): WebDAV locks binding other protocols, theirs refusing WebDAV with 423, one lock table for a volume's shares, a lock on nothing, a lock following its path. Snapshots (ADR-0029): the hidden folder, reads, refusals, COPY out of a snapshot. Locks across restarts (ADR-0030): LOCK's locks saved and a request's not, held again with their tokens, released by an administrator; expired ones and those of deleted volumes forgotten. A volume renamed with a file locked: the token still writes, a write without it is refused, the saved lock names the new name (ADR-0052). A sign-in refused after many wrong passwords: 429 with `Retry-After`, no password asked for (ADR-0057). |
| `adapter/sftp` | A real SSH + SFTP client: sign-in, the share list, every file operation, read-only shares, confinement, revocation mid-session, quota errors, shutdown, host keys; symlink, readlink and lstat, operations through links, none out of the share; OpenSSH's hard link extension, in one share. Owners' ids, ACLs held to, chown by the rules. Other protocols' locks refusing reads, writes, renames and deletes. Snapshots (ADR-0029): the hidden folder, reads, every change refused. |
| `adapter/nfs` | A real NFSv3 client over TCP: access by client address on every request, a connection's requests handled at once (64 stable WRITEs sent together, none answered with attributes from before; the fork's own tests in `nfsv3`: replies as requests end, the cap of 128, the lock manager in order, waiting for requests at shutdown), files and directories, unstable writes held until COMMIT and gathered into whole blocks, the write verifier across restarts, idle commits, handles across renames and restarts and refused when forged or outside the share, ACCESS and owners, read-only shares, exclusive create, NOSPC and NOTEMPTY; SYMLINK, READLINK, LINK (and NFS3ERR_XDEV across shares), link counts and FSINFO's link properties. Owners shown, ACCESS from the ACLs, clients acting as their network's user, chown, a write through another client's open file refused. Other protocols' locks refusing reads, writes, renames and deletes with NFS3ERR_ACCES. Snapshots (ADR-0029): the hidden folder, NFS3ERR_ROFS, file ids and modes, open files kept apart, handles across a restart and stale after a deletion. Locks (ADR-0030): NLM and NSM over TCP and UDP, shared and exclusive locks among clients and against other protocols, waiting locks granted by calling a fake client back, reboots, saved locks after a restart, the port mapper; Linux's own NFS client mounted without nolock (in the `shares` service). NFSv4 (ADR-0031), with the fork's test client: the pseudo-root by client address, NFSv3's handles, stale ones; files made by OPEN in every create mode, unstable writes and COMMIT, SETATTR, folders, links, renames, change attributes; share reservations; locks refused by NFSv4, NLM and other protocols' owners, FREE_STATEID, leases, saved locks reclaimed in a grace period that RECLAIM_COMPLETE ends, those not reclaimed released; extended attributes in pages, none over 4.1; read-only shares; listings in pages. Linux's NFSv4 client at 4.2 and 4.1 (in the `shares` service): files, extended attributes with getfattr and setfattr, snapshots, locks across protocols and a restart, an administrator's release, ACLs with nfs4_getfacl and nfs4_setfacl. Lock notices and read delegations (ADR-0043), with a callback server: waiting clients told when a lock goes, over any protocol or lapsed; delegations kept by file, refused to write, while another client writes, for snapshots, reclaims and soon after a recall, recalled at once for every protocol's changes and revoked 5 s after a recall not answered; Linux's client taking a waited lock at once, reading delegated files again without asking, and seeing a change over SMB at once, across a restart too. |
| `adapter/nfs/nfsv4` | Upstream's protocol tests of the fork: sessions, the slot reply cache, COMPOUND limits and tags, PUTFH and LOOKUPP, names, client identity and lifecycle, over its in-memory filesystems. |
| `adapter/fuse` | A real FUSE mount (the `shares` service: root, `/dev/fuse`), used as different Unix users: reading and writing, read-only and unknown callers, root's metadata-only access, access checked on every request including open files, renames by other protocols, full volumes, files held open stored, children never inheriting the device; volume snapshots in each share's hidden directory, read-only and grant-checked; links made with `ln -s` and followed by the kernel, attributes with `setfattr` and `getfattr`, and setxattr's flags from a helper process run as a test user; hard links with `ln`, link counts and inode numbers, and a file moved out of the share unreadable through a descriptor opened before. Owners and ACLs: owners shown, ACLs held to per user, access(2), Samba's ACL attribute read and written, taking ownership. Locks (ADR-0028): POSIX and open file description locks from a helper run as a test user, `F_GETLK`, release on close, WebDAV locks refusing the mount; other protocols' changes shown at once with hour-long caches. Changes told (ADR-0030): an inotify watch on a share's folder sees every kind of change other protocols make, once each, and none of the mount's own; a replay's answers go to its thread only; SMB lock holders named. |
| `adapter/smb` | smb.conf, the password file and the accounts as rendered (everywhere); then real Samba and smbclient (the `shares` service): read-write and read-only users, refused passwords and root, SMB2 refused, sessions encrypted, revocation, a password change ending a live session, snapshots as Previous Versions; links followed inside a share only, DOS attributes, a Windows stream, Finder info and a resource fork; hard links with smbclient. ACLs set with smbcacls, enforced by Samba and the volume, inherited marks kept, ownership taken; groups in /etc/group with their members. Samba's RPC servers (ADR-0027): share lists per user, names and SIDs both ways with rpcclient, a killed server started again. Locks (ADR-0028), with an impacket client (`testdata/smbc.py`): SMB locks binding other protocols, other users' locks and share modes, WebDAV locks binding SMB; leases, and none on a share with caching off. Change notifications (ADR-0030): an SMB client watching a folder is told of other protocols' changes. |
| `adapter/s3` | The embedded versitygw (ADR-0032) over a volume with real block sizes, driven by the AWS SDK for Go v2 over HTTPS with its trailing CRC32 checksums, and by minio-go over plain HTTP with chunk-signed uploads: objects as files owned by their user, ranges, conditions, checksums, metadata and rclone's mtime, refused keys and key conflicts, folders, listings in S3's order with pages, copies (sharing the source's blocks in a volume, ADR-0062), deletes pruning folders; buckets per user, read-only grants, ACLs inside a share, keys refused and access revoked at once; multipart uploads, part checks, part copies, aborts and the sweep of unfinished ones; other protocols' files, ETags and locks; links within the share; snapshots read-only. The staging file's 4 MiB blocks against a copy's 16 MiB ones, counted in bytes (ADR-0071). |
| `auth/totp` | Authenticator app codes (ADR-0058): RFC 4226's and RFC 6238's test vectors, one step either side and not beyond, a code taken once, codes typed with spaces, the `otpauth://` link. |
| `auth/guard` | Sign-in protection's rules (ADR-0057): ten different wrong passwords block an address for an hour, the same one counted once, new guesses keeping the block, the window, IPv6 by its /64; an account refusing new places but not known ones; recovery keys for the address alone; unblocking and lifting; the latest tries; a bound on what it holds. |
| `alert` | Channels checked and refused in plain words; email against a fake SMTP server -- STARTTLS required when chosen, TLS from the start, PLAIN and LOGIN, the message's headers and quoted-printable body; ntfy's request and priorities; webhooks as JSON, Discord and Slack; errors that never show a webhook's secret path (ADR-0050). |
| `server` | The control plane: setup, sessions, users, accounts (folder, S3, Google sign-in against a fake Google), the pool lifecycle including growing with an open file and draining, shares, import on a new machine, key slots, recovery keys and passphrases and imports with them, master key rotation (ADR-0044), maintenance; small files packed end to end and imported, and against a slow provider with packing off and on, counting the requests the writes wait for (none with packing) and the blocks stored (`TestSmallFilesOverASlowProvider`); the pool passing fetch-ahead requests to the cache, and the new counters exported. User ids for everyone, groups, ids after an import, grants and NFS clients acting as their users. S3 access keys: sealed, looked up, last use, deleted keys and users refused at once. Alerts (ADR-0050): channels added, tested, changed keeping their secrets and told when removed; each problem sent after its wait, to the channels that want it, tried again, reminded daily and fixed; a restart keeping what can't be told yet; locked after a restart, told only once the Tang server was asked, and fixed when it unlocks; channels moving with an imported pool, the log and state not. Users in the web app (ADR-0051): a share-only user signs in, and one who unlocks the node; their own password changed with the current one, while a private volume is locked: its copy sealed again, the old sessions ended, and the new password opening it after a restart. Changing a volume (ADR-0052): protection changed with files and packs, every block moved and read back; paused at daily limits until the next UTC day, through a restart, going on when limits rise; cancelled by choosing the old protection; a recorded change made after a restart; refused without room; an alert after a stop that lasts. A rename moving shares, a move under way and kept locks, refused for bad, taken and missing names; finished after a restart either side of the volume's rename; a private volume's key copies sealed again under its new name, refused while locked. A volume made private: its key's holders, its file keys re-wrapped, locked after a restart and opened. Sign-in protection (ADR-0057): wrong passwords counted over every protocol, addresses blocked and accounts refusing new places, known places, the alert and metrics; sessions listed and signed out. A second sign-in step (ADR-0058): turned on with the password and a code; the code after the password, taken once; recovery codes once and replaced; five wrong codes and five minutes ending a sign-in; wrong codes blocking an address; after a restart the password unlocking and the code signing in; app passwords over WebDAV and SFTP, only they with a step, never the web app or a locked private volume; required of administrators or everyone; turned off by an administrator; a login link skipping it. The activity log (ADR-0059): changes recorded with who, where and what changed, never secrets; nothing for a change that changes nothing; filters, pages, a year kept, someone's own activity; TritonDrive's own entries and the command line's. The hourly sweep of old trash and idle uploads (ADR-0060). Copies to another volume as jobs: progress, cancel, a restart stopping them (ADR-0062). Public links (ADR-0061): off until on, shares that allow them, made by users and administrators, opened as their maker with their rights now, renamed and moved, gone in the trash and out of the share, expiry, passwords and their cookie, a locked private volume, the code shown again after a key rotation, removed with their user, recorded in the activity log. Saves (ADR-0067): files whose close returned, and one sent as an upload, come back on a new machine from the accounts as they were that moment, with the journal's and the packs' timers at an hour; packing over a slow provider with faster saves, and what waiting costs; faster saves turned on and off, logged and shown; a journal that should run and doesn't. Saves one after another against accounts that refuse requests beyond six a second: all succeed, the pool says it is slowed, and saves speed up again (`TestSavesEaseOffForBusyAccounts`, ADR-0068). Uploads at once (ADR-0069): a 64 MiB file to accounts 500 ms away well under the eight seconds its blocks one after another took (`TestBigFileGoesUpAtOnce`); one to accounts taking three requests a second, as Google Drive, refused at first, saved with no account resting, each paced, the pace a metric (`TestBigFileToBusyAccounts`, ADR-0070). |
| `adapter/httpapi` | Every endpoint over HTTP, CSRF, error statuses, the Google redirect, snapshots (take, list, browse read-only, restore, locks), links in the file browser, and how many names a file has. Groups and permissions (ADR-0026): every kind of entry by name, a tree replaced, removal, bad requests, deleted groups by id. Files in use (ADR-0028): 423 under other protocols' locks. The locks list and its release (ADR-0030), for administrators only. S3 keys (ADR-0032): by people and administrators, lists without secrets, the endpoint in the state and on shares. Alerts (ADR-0050): the routes behind sign-in, secrets never returned, a test's failure as 502, a removed channel told in its own format. Users in the web app (ADR-0051): the administrators' routes refused; a share's files as the user, inside its folder (`..` and a link leading out stop there), with ACLs, owned by them, read-only refused, error paths as the share sees them; a locked share opened by its name, with nothing that names its volume; changing their own password. Changing a volume (ADR-0052): `PATCH` with `profile` and `name`, `moving` on the list, `POST …/private`, and their refusals. Addresses through trusted proxies, 429 `too_many`, the sign-in protection view, sessions (ADR-0057). The second step's routes: the code after the password with no cookie before it, `start_again`, recovery codes, the setup at sign-in, app passwords, the requirement, an administrator turning one off, the code after unlocking (ADR-0058). The activity log's routes and its CSV; restores and permission changes recorded; every change route a test calls records something or is listed as quiet (ADR-0059). The trash's routes, uploads that ask and go in pieces, a share's trash and uploads as its user, search, zips and previews (ADR-0060). Copies and thumbnails' routes (ADR-0062). Public links' routes: open to anyone with no session, read-only, a file's link rooted at its parent, downloads counted, passwords, every error code (ADR-0061). A volume's faster saves set with PATCH, shown with the pool's, and its saves' waits (ADR-0067). |
| `webui` | The embedded application, the placeholder, security headers; a public link's page, not indexed. |
| `cmd/tritond` | Options, keys, health check — and **the whole NAS end to end**: setup, accounts, pool, volume, users, share, WebDAV and SFTP, restart, with a WebDAV lock held across it, listed and released (ADR-0030); the NFS port mapper telling the public port. |
| `web/` (vitest) | Formatting and parsing, routing, the API client, the shared components (menus with keyboard navigation, toasts, meters, modals, copy fields, theme), setup, sign-in, sidebar and theme switching, and the main flows of every page against a fake API: account cards and the add-account wizard, pool creation and import, drain and remove, volume creation, the file browser's sorting, drag-and-drop upload and row menus, shares and users. the Permissions dialog (entries, where they apply, owners, replacing below), groups and NFS clients acting as a user (ADR-0026). Files in use, and NFS mount commands with or without `nolock` (ADR-0030). Settings → Alerts (ADR-0050): adding each kind of destination after a test, the server's refusals shown, a saved one tested and changed without its secrets, removed after confirming; what is wrong now, and what was sent lately. Users in the web app (ADR-0051): *Browse* on My shares, a share's file browser read-write, read-only and locked, a locked share showing nothing of the last one, and Settings → Password. Changing a volume (ADR-0052): *Change protection* with choices the pool can't give greyed out, the room it needs and the warning for less; the card's progress and pauses; *Rename*, refused while locked; *Make private* after confirming. Where you're signed in, sign-in protection, and signing a user out everywhere (ADR-0057). The second step (ADR-0058): the code after the password or after unlocking, a recovery code, the password asked again, the step added at sign-in with the recovery codes; Settings turning it on and off, new codes, requiring it, app passwords; an administrator turning a user's off. The activity log (ADR-0059): its entries, filters, *Show older* and the CSV link; Settings' recent activity. The file browser's everyday work (ADR-0060): uploads asking, skipped, folders, in pieces resumed and given up; several ticked and deleted, moved, zipped; search; previews; the trash. Copies in a volume and to another, followed and cancelled; thumbnails and the grid (ADR-0062). Public links (ADR-0061): the switch, making, changing and removing one, a share that doesn't allow them, every link for administrators, a user's own; the link's page asking for a password, saying why a link doesn't open, a file and a folder. |

## Integration tests

Tests needing real infrastructure -- MinIO via testcontainers-go, a real SFTP
client, a real S3 client -- go in this tree, build-tagged `integration` so the
unit run stays fast and hermetic. Run them with `make test-integration`. A real
provider driver's integration test runs `backendtest.Run` against it.
