# TritonDrive — guide for contributors and AI coding agents

Read this first. It is the project's working memory: what the system is, how
it is built and tested, the rules that are not negotiable, and where the
reasoning behind past decisions lives. Keep it current when any of that
changes.

## What TritonDrive is

A NAS whose disks are cloud storage accounts. A **pool** spreads encrypted,
erasure-coded blocks across many accounts (several Google Drives, S3, R2, B2,
…) so that no provider can read the data and losing an account loses nothing.
**Volumes**, directories and files live on the pool and are served over
ordinary NAS protocols.

| NAS concept | TritonDrive | Where |
| --- | --- | --- |
| Disks | Cloud accounts | L1a `blockstore/backend` |
| RAID / storage pool | Redundancy profiles, placement, repair | L1b `blockstore/redundancy`, pool format in `blockstore/pool` |
| SSD cache | Local cache of ciphertext | L1c `blockstore/cache` |
| Encryption | Framed AEAD, per-file keys | L2 `crypto` |
| Volumes, directories, files, snapshots | Namespace and metadata | L3a `vfs` |
| SMB / NFS / S3 / SFTP / WebDAV shares | Protocol adapters | L3b `adapter` |
| Management UI | Web app | L4 `web/` |

## Status

All four layers work end to end (November 2026); `tritond` is a usable NAS.

- **Layer 1 (the pool)**: `docs/architecture/layer1.md`, R1–R15. Providers:
  `memory` (mock), `folder`, `s3`, `gdrive` (ADR-0014), `onedrive`
  (ADR-0053).
- **Layer 2 (encryption)**: `docs/architecture/layer2.md`, L2-R1–R11. Local
  and mock KEKs, kept in key slots and rotated from Settings (ADR-0044);
  private volumes with keys of their own (ADR-0045), opened by service
  accounts' tokens (ADR-0046); no cloud KMS drivers.
- **Layer 3 (volumes, files, shares)**: `docs/architecture/layer3.md`,
  L3-R1–R21: `vfs`, `vfs/acl`, `vfs/meta`, `adapter/webdav`, `adapter/sftp`,
  `adapter/nfs`, `adapter/fuse`, `adapter/smb`, `adapter/s3`, `adapter/nvme`.
- **SMB and NFS** (ADR-0020): NFS is a fork of go-nfs in the daemon
  (`adapter/nfs/nfsv3`, its README lists the changes), access by client
  network, file handles from never-reused inode ids, unstable writes held
  until COMMIT, a listing kept while a client pages through it and its
  first page with attributes short, for Linux's client, and a handle's
  path found once a request, entries then read by id (NFSv4 too,
  ADR-0039). SMB is Samba over a FUSE mount (`adapter/fuse`) run by
  `adapter/smb`, in its own image (`runtime-smb`: root, `/dev/fuse`,
  `CAP_SYS_ADMIN`); each user has a random SMB password (sealed NT hash) and
  a Unix account `td-<name>` whose id the mount maps back to the user, so
  grants are checked on every request; Samba keeps an open connection
  read-only through a reload, so someone given write access to a share
  they could only read loses their SMB sessions and reconnects. SIGHUP
  reloads only the listening smbd; `smbcontrol` tells each connected
  client's. The mount keeps each folder it lists
  (`vfs.Folder`), per share and actor, for the lookups and extended
  attribute reads that follow, until a change spoils it (ADR-0039).
  `adapter/smb` also runs Samba's RPC
  servers (share lists; names and SIDs), one samba-dcerpcd each
  (ADR-0027): Docker Desktop holds every `bind()` ~10 ms in a seccomp
  filter, and one samba-dcerpcd's own SIGCHLDs then interrupt its binds.
  Tests needing root and `/dev/fuse` run in the `shares` compose service
  and skip elsewhere.
- **Layer 4 (server, API, web app)**: `docs/architecture/layer4.md`,
  L4-R1–R22: `server`, `adapter/httpapi`, `webui`, `web/`, `cmd/tritond`;
  optional sign-in through an OpenID Connect provider such as authentik
  (`auth`, `auth/oidctest`; ADR-0015).
- **Databases** (ADR-0016): the system records (`server/systemstore`), the
  namespace (`vfs/meta`) and the placements (`redundancy`) are interfaces
  with drivers chosen by name (`dbdriver`, `TD_DATABASE`); SQLite is the
  only driver, with parallel readers and one writer (`sqlitedb`). A new
  driver must pass `systemtest`, `metatest` and `placementtest`. Snapshots
  are SQLite files whatever the driver.
- **Speed figures and metrics** (ADR-0017, `observability`): every account
  request, database operation, pool block, share request and API call is
  measured; per-account speeds (rolling one-minute buckets) and on-demand
  speed tests show in the web app (`/api/performance`,
  `/api/accounts/{name}/speedtest`) and Prometheus scrapes `/metrics` with
  `TD_METRICS_TOKEN`. `TD_DEBUG_LISTEN` serves pprof. Each node has its own
  registry; tests scrape `Server.Metrics().Handler()`.
- **Reads** (ADR-0018): the cache serves range hits straight from disk,
  unverified (Layer 2 authenticates frames; whole-block reads are
  verified), and each `vfs.File` reads through its own `crypto.ReadAhead`,
  so sequential reads of any size cost about one request per block.
  `server.BenchmarkDownload` measures downloads end to end. Fetching ahead
  (ADR-0023): once a handle has read about a block in order, its
  `ReadAhead` asks the store (`blockstore.Prefetcher`, implemented by the
  cache and forwarded by `stack.Stack` and the server's pool) for the next
  four blocks in the background; a second cache miss in one pack within
  30 s reads the whole pack and keeps its other pieces
  (`blockstore.NeighbourReader`, redundancy). The memory provider models
  latency and a shared download line (`memory.Link`), and
  `e2e.TestReadSpeedOverASlowProvider` measures reads over it.
- **Volume snapshots** (ADR-0021): generations in the namespace -- a
  snapshot freezes one; the first change to a record a snapshot can see
  keeps it in `history` with its block references (rule 15). Views
  (`Volume.Snapshot`) are read-only `vfs.Volume`s; `Volume.Restore` copies
  entries back as new inodes over the same blocks. `FS.RunSchedule` (every
  minute, from the server) keeps N hourly/daily/weekly/monthly per volume;
  locks; quota counts live data only. Over SMB the FUSE mount shows them
  in each share's hidden `.tritondrive-snapshots`, which Samba's
  `shadow_copy2` offers as Previous Versions.
- **Small blocks are packed** (ADR-0022) in Layer 1: with the cache and
  `TD_PACK` (on by default), blocks under 1 MiB are acknowledged once
  journalled and uploaded together as packs of about 4 MiB (cache
  `PackOptions`, `redundancy.PutPacked`); each stays addressable by its own
  id through the `pieces` table, so nothing above changes. Compaction and
  purging of retired packs run in maintenance; snapshots flush the cache
  first (rule 16). A repair that finds a pack lost moves its pieces that
  still read into a new pack (ADR-0063).
- **Small synced writes are logged** (ADR-0054) in Layer 3, on volumes
  with faster saves (ADR-0067): with the cache
  and `TD_WRITE_LOG` (on by default), a write to part of a block is a
  patch, and a sync of patches alone appends them, sealed with the file's
  key, to `vfs/writelog` in the data directory's `writelog` folder; the
  file's logged writes live per file in `vfs/logged.go`, read by every
  handle, and are merged into blocks when the file is quiet or something
  needs them there, and at start after a crash. Private volumes don't log.
  NFS lets go of its shared handle while a stable write or COMMIT waits
  for the log (`File.SyncLater`). `TD_TEST_WRITELOG=1` runs the vfs tests
  with a log (`make test-writelog`, part of `make check`).
- **NFSv3 handles a connection's requests at once** (ADR-0055), as NFSv4
  does: the fork's reader reads each record whole, runs NFS requests on
  their own (at most 128 per connection) and keeps MOUNT and `Programs`
  (the lock manager) in order. Anything in the NFS handler must be safe
  for requests at once on one file. `nfsv3.Server.Track` lets `Close`
  wait for them before committing open files.
- **Disks over NVMe/TCP** (ADR-0056): `vfs/disks.go` keeps a disk as
  pieces -- ordinary files of about 64 MiB, of 4 MiB blocks
  (`vfs.WithSmallBlocks`, ADR-0071) -- in each volume's hidden
  `.tritondrive-disks` area, reached only through `Volume.OpenDisk`;
  `adapter/nvme` is the NVMe/TCP target and discovery. It asks the
  control plane which disks a machine may use (`Server.HostDisks`,
  `adapter.DiskDirectory`) and drops machines that lost access when
  `Changed()` fires. One machine at a time; locking a private volume lets
  go of its disks first (`releaseDisksOn`). Off unless `TD_NVME_LISTEN`.
  The kernel tests (service `disks`) need nvme-tcp in the Docker host's
  kernel and skip without it; in CI a skip fails (`SKIPS=fail`,
  `test/noskips.sh`).
- **Sign-in protection** (ADR-0057): every password check goes through
  `auth/guard`, in memory, by address and by account: `refuseGuessing`
  before the check, `wrongPassword` after a wrong one, `signedInFrom`
  after a right one (`server/signins.go`). A new path that checks a
  password must do the same. Who a request is from travels in its
  context (`adapter.WithPeer`): `httpapi.Proxies.Wrap` sets it from the
  connection or, behind `TD_TRUSTED_PROXIES`, `X-Forwarded-For`; SFTP in
  its password callback. A refusal is `*adapter.TooManyError`: 429
  `too_many` with `Retry-After`.
- **A second sign-in step** (ADR-0058, `server/secondstep.go`,
  `auth/totp`): a password sign-in for someone with a step returns
  `*server.NeedSecondStep`, and `FinishSignIn` takes the code. The
  app's secret is sealed like every secret, so codes are checked only
  once the node is unlocked. Waiting sign-ins live in memory. WebDAV and
  SFTP check `verifyShare`: an app password first, then the password,
  refused for someone with a step. App passwords never open private
  volumes or unlock the node: those keys come from the password.
  `tritond login-link` skips the step.
- **The audit log** (ADR-0059, `server/audit.go`): a change that works
  calls `s.Record(ctx, Entry{...})` with a plain sentence and its
  `Changes` (`changes.add` skips equal values; `secret` never keeps a
  value). Who acts travels in ctx: `httpapi` sets `server.Acting` on
  every route, the CLI `FromCommandLine`, and `recordByNode` writes
  TritonDrive's own (jobs' ends, blocks). A request that changes
  nothing calls `s.unchanged(ctx)` (`server.Unchanged` in an adapter).
  `httpapi` checks that a change route answering 2xx recorded
  something or is in `quiet` (`httpapi/audit.go`); tests set
  `API.Unrecorded` to fail. So a new change route needs a record,
  `unchanged`, or a `quiet` entry. File changes aren't recorded.
- **The file browser's everyday work** (ADR-0060): the trash is a third
  hidden area (`vfs.TrashArea`, `vfs/trash.go`). `Volume.Trash` renames
  an entry there under an id (`t…`) with a note in
  `user.tritondrive.note` -- where it was, who, when; `ListXattrs`
  leaves out every `user.tritondrive.*` name -- and `Untrash`,
  `DeleteTrashed` and `EmptyTrash` act on it. Only the web app's delete
  calls it. Web uploads (`vfs/webuploads.go`) are files `w…` in the
  upload area, written at the offset they have and put in place by
  `FinishUpload`: `ExistsFail`, `ExistsReplace` (the old file linked
  into the trash first, `keepReplaced`) or `ExistsKeepBoth`. Leaving a
  hidden area (`Place`, `Untrash`) drops the note.
  `server/trash.go` sweeps old trash and idle uploads hourly. The routes
  are in `httpapi/files.go`, quiet in the audit log; `PUT …/content`
  still replaces unless `exists=fail` or `keep`, for scripts.
- **Copies and thumbnails** (ADR-0062): `Volume.Copy` makes new inodes
  over the same blocks in one transaction, like a restore; WebDAV `COPY`
  and S3 `CopyObject` call it. `server/copies.go` runs copies to another
  volume as jobs (`StartCopy`, `Copies`, `CancelCopy`; states in
  `Copy*`, JSON snake_case). Thumbnails are `vfs/thumbs.go`: a fourth
  hidden area, `vfs.ThumbArea`, files named by inode and a tag hashed
  from the size and block ids, `.none` markers for files that can't
  have one; `SweepThumbnails` runs in `server/trash.go`'s hourly sweep.
  `httpapi/thumbs.go` serves them.
- **Public links** (ADR-0061): `server/publiclinks.go`. The node switch
  is the `public_links` setting; a share's is `Share.Links` (migration
  17 added it and the `links` table). A link stores its inode, not its
  path: `linkTarget` finds it again as its maker, through their grants
  now. Not finding it, for whatever reason, is `ErrLinkGone`
  (`errLinkOff` too), so a visitor learns nothing; only a locked node or
  volume is `ErrLinkUnavailable`. The code is sealed (`s.seal`, resealed
  on key rotation) and looked up by its SHA-256. The password cookie is an HMAC
  over the id, its expiry and the password hash, with a key kept in
  memory: a restart or a new password ends it. Uses write through
  `s.sys.Update` (they change nobody's access), `used` at most once a
  minute. `httpapi/publiclinks.go` has the `open` routes under
  `/api/l/{code}`; `inLink` makes a `place` rooted at the entry (a
  file's parent, with `?path` forced) and counts downloads from byte 0.
  The web app shows `/l/{code}` (`webui` serves it, `noindex`) through
  `PublicLinkPage` in `main.tsx`, before `App`, with `{link: code}` as
  its `Place`.
- **Symbolic links and extended attributes** (ADR-0024): a third kind of
  entry, and a column of every record, so snapshots, restores and pool
  imports keep both. `vfs` path operations never follow a link;
  `Volume.Resolve` follows them for SFTP, WebDAV and the web application,
  never out of the share (rule 18). NFS clients and the kernel under Samba
  follow them themselves. `user.*` attributes only, 64 KiB an entry; the
  FUSE mount serves them, and Samba keeps DOS attributes, streams
  (`streams_xattr`) and Mac metadata (`fruit`) in them.
- **Hard links** (ADR-0025): names live in their own table (`names`,
  keyed by directory and name), so a file can have several; an inode goes
  with its last name, counts once towards the quota, and keeps a count of
  its names (`links`). Changes name the names they unlink or rename
  (`meta.Change.Unlink`, `RenameUpdate.OldName`), restores take names, and
  `names_history` keeps the names snapshots saw (rule 15). Shares reach a
  file through any of its names inside them (`Volume.PathIn`). SMB, NFS
  (LINK, rewritten in the fork) and SFTP (OpenSSH's extension) make them.
- **Owners and ACLs** (ADR-0026): every user has a user id, groups have
  group ids and members (`systemstore` schema 4). Inodes have an owner, a
  group and an ACL id (namespace schema 6; distinct ACLs stored once in
  `acls`, counted by triggers). `vfs/acl` is the model: NFSv4.1/Windows
  entries, `Granted`, `Inherit`, `Normalize`, and Samba's encoding. Every
  `vfs` call acts for the context's `vfs.Actor` -- nobody if none, rule
  19; adapters use `Grant.Context`, the web app `vfs.System` for
  administrators and the share's grant for everyone else (ADR-0051). Samba reads
  and writes ACLs through nfs4acl_xattr and the attribute
  `user.tritondrive.acl`, which the FUSE mount answers from the volume.
  No ACL means everyone the share lets in.
- **Locks and changes across protocols** (ADR-0028): one lock table in
  `vfs` (`locks.go`), in memory, by inode id; a lock binds every other
  protocol, never its own (rule 20). The FUSE mount takes Samba's POSIX
  locks (`posix locking = yes`) and answers `F_GETLK`; WebDAV mirrors its
  locks on files into it, with one lock table per volume (its own since
  ADR-0030).
  `vfs.FS.Watch` tells of every change; the mount drops what the kernel
  cached of other protocols' changes. Samba keeps SMB2 leases; a share's
  `SMBNoCaching` turns them off (systemstore schema 5). Samba's run and
  lock directories are 0755, or smbd processes of different users drop
  each other's opens and locks as stale.
- **Snapshots over every protocol** (ADR-0029): each share's hidden
  `.tritondrive-snapshots` folder over NFS, WebDAV and SFTP as over SMB.
  `adapter.Grant.Route` sends a share path to the share, the folder or a
  snapshot's read-only view (a grant with the view as its volume);
  WebDAV's file system and SFTP's resolve route every path. NFS gives each
  snapshot, and the folder, a read-only file system of its own, with
  28-byte handles carrying the snapshot, open files keyed by it, and
  file ids of their own.
- **One WebDAV address for all shares** (ADR-0064): `/dav/` lists the
  user's shares as folders, from `adapter/webdav/top.go`, a read-only
  file system holding only the shares' own folders. Changes there, and
  `PROPFIND` with `Depth: infinity`, answer 403. The mux answers `/dav`, not
  only `/dav/`, with no redirect. The web app shows it as *All shares in
  one place*.
- **Never fewer pieces** (ADR-0065): `storeAs` stores a block with its
  profile's write quorum or fails; rests and refused credentials no longer
  lower it. With too few domains taking shards it fails before uploading,
  naming the accounts (`restNote`); a rate refusal with nowhere else to go
  waits out the account's first rest, within `writeRateBudget` (45 s).
  `ProfileStatus` gives `WriteQuorum` and `Taking`; the pool status lists
  `blocked` profiles a volume uses, health "attention", a pool page banner
  and a `saving-blocked` warning after 10 minutes.
- **Changes as they are made** (ADR-0066): `sqlitedb.Watched` names a
  database before it opens; a pre-update hook records the keys each write
  touches, and `Watch.Cut` reads those rows as they are (`sqlitedb.Apply`
  replays them). `stack.RunJournal`, every 5 s: cut Layer 3's databases,
  `Cache.Settle` the waiting blocks, cut the placements, seal, upload to
  `RecordCopies` failure domains (`Store.PutRecord`) as
  `td/<pool>/j/<epoch>/<n>`. Epochs start with a snapshot
  (`SnapshotWith`, its `journal` part); import applies the batches up to
  the first gap (`ImportReport.Journal`, `ApplyJournal`). While it runs,
  `storeAs` needs `recordNeed` domains taking uploads. The server watches
  `system.db` (`sqlitesystem.MergedTables`) and `metadata.db`, starts the
  journal once the namespace is open, shows `changes` and alerts after
  10 minutes waiting. Watched conformance runs (`watchtest.Check`) replay
  every suite row for row.
- **A save returns once it is in the accounts** (ADR-0067): a sync,
  flush or close in `vfs` commits without waiting, `storeLeft`, then
  `startSave` takes a ticket from `blockstore.Saver` (`stack.Saving`, the
  server's `switchStore.Saving` across stack swaps) and waits after
  unlocking, at most `Options.SaveWait` (30 s, then `ErrNotSaved`). The
  journal cuts for a ticket as soon as the batch before is up, no sooner
  than its gap after the last cut; saves share cuts. The gap (ADR-0068) is
  `Gap` (100 ms), raised to 1 s doubling to 5 s by each cut that finds new
  refused uploads (`JournalOptions.Refusals`, the server's
  `Metrics.UploadRefusals`, counted per attempt inside the retries), and
  halved by each cut after 10 quiet seconds; the pool's `changes.slowed_to`
  and `journal_gap_seconds` show it. `CommitContext` is a commit that is not a
  save (FUSE pause, disk pieces); `CloseUnsaved` a close that is not one,
  for an upload written aside, which `FinishUpload` and S3's `placeOr`
  then save whole with `Volume.SaveFile`. Volumes with `fast_saves` (namespace
  migration 10) keep ADR-0035/0054's promise; `PATCH /api/volumes` with
  `fast_saves`, audit `volume.saves`, the pool's `fast_saves`, metrics
  `save_waits_total`, `volume_fast_saves`. The server's `journalOff`
  shows a journal that should run and doesn't.
- **Locks that last, NFS locks, changes told** (ADR-0030): adapters save
  the locks that should outlive a restart through `adapter.LockKeeper`
  (the server writes them behind into systemstore's `locks` table, schema
  6) and take them back with `Restore` when tritond starts. WebDAV keeps a
  lock table of its own (`webdav/locks.go`). NFS serves NLM 4 and NSM 1 on
  the NFS port (TCP through the fork's `Programs` hook, and UDP) and a
  port mapper on 111 (`nfs/portmap.go`, `nlm.go`, `rpc.go`;
  `TD_NFS_LOCKS`). `/api/locks` lists every lock, and releases WebDAV and
  NFS ones (`Server.Locks`, `ReleaseLock`). The FUSE mount replays other
  protocols' changes through itself, so inotify -- and Samba's change
  notifications -- tell of them (`fuse/replay.go`, rule 21).
- **NFSv4.2 and 4.1** (ADR-0031): a fork of tailscale/nfsv4
  (`adapter/nfs/nfsv4`, README.md lists the changes) on the NFS port beside
  NFSv3, routed by each connection's first call (`nfs/demux.go`).
  `nfs/fs4.go` is its FS: a pseudo-root of the client's shares, NFSv3's
  handles, grants and open files, the change attribute from
  `vfs.Entry.ChangeTime`, extended attributes (4.2) and ACLs.
  `nfs/locks4.go` keeps its locks in the lock table as protocol "nfs",
  saves them ("nfs4" records), and releases those not reclaimed when the
  grace period ends. Kernel tests use nfs4-acl-tools (shares image).
- **S3** (ADR-0032): `adapter/s3` embeds versitygw (`embedgw`, pinned in
  `go.mod`), which does the protocol; this package is its account lookup
  (`keys.go`, users' S3 access keys from `server/s3keys.go`, secrets
  sealed) and storage backend (shares as buckets, keys as paths). Writes go
  to the volume's hidden upload area (`vfs.UploadArea`, reached only by
  `Volume.Uploads`) and are put in place by `Volume.Place`; multipart
  uploads keep their parts there. Only one gateway runs per process.
  versitygw compiles in integrations nothing uses (Azure, Kafka, NATS,
  Vault, LDAP and more); its interface uses the AWS SDK's types, so an
  upgrade can need small fixes. `user.tritondrive.*` attribute names are
  the VFS's own, so S3's metadata is `user.tritondrive-s3`.
- **Losses** (ADR-0040, ADR-0041): a repair that finds too few intact
  shards records the block lost in the placement database (`lost`,
  `ErrLost`, a kind of `ErrCorrupt`); the pool's health is "lost" while a
  file or a snapshot uses one, and `/api/pool/lost` lists the files. The
  HTTP drivers watch their requests (`backend.Watch`): nothing moved for
  20 s is `ErrNoAnswer`, which `WithRetry` leaves to Layer 1. Inside the
  retries, `backend.LimitUploads` paces each account's uploads at once
  (ADR-0069: 4, up to 16, halved by a refusal, retries first) and, once it
  refuses one, a second (ADR-0070: half what it took, at least one, a
  provider's Retry-After holding them all), and Drive
  and OneDrive accounts have their own connections (`backend.Connections`,
  Drive's HTTP/1.1). A commit stores its blocks at once
  (`crypto.Engine.WriteBlocks`, `Options.ParallelPuts` 8). Refused
  credentials are `ErrCredentials`; health keeps an account so until a
  request to it succeeds, and placement leaves it out. A shard refused for
  rate with nowhere else to go waits out its account's first rest, up to
  45 s, then fails the write (ADR-0065); a read held up only by shards
  refused for rate waits and asks again, for up to 30 s. Accounts show `full` and
  `problem`. The bench's `losses` and `recovery` suites
  (PLAN.md, phase 4) check them.
- **New credentials** (ADR-0042): a Drive account signs in again
  (`POST /api/accounts/{name}/google`, the sign-in state's `again`), as the
  same Google account only; other accounts take new credentials
  (`PUT /api/accounts/{name}/credentials`, `Field.Credential`) for the
  same storage only. `recredential` probes them, checks a pool member
  holds the pool's data as seen with them, stores them and reloads the
  pool. cloudsim keeps Google's revocations and replaces S3 keys.
- **NFSv4 read delegations and lock notices** (ADR-0043): `vfs.FS.Guard`
  calls guards before every change with the inodes it touches; the NFS
  adapter's guard recalls delegations, kept by inode in the fork
  (`ObjectKeyer`), and waits 5 s at most. `TD_NFS_DELEGATIONS`, on by
  default. A refused blocking lock gets CB_NOTIFY_LOCK when one of the
  file's locks goes (`vfs.Volume.LockGone`). macOS's NFSv4.1 client is
  still untested.
- **Key slots and master key rotation** (ADR-0044): `keys.Keeper` keeps
  the master keys sealed in `keyslots.json` -- node, recovery and
  passphrase slots, X25519, a MAC under the current master -- and the pool
  a copy (`td/<pool>/keys`; the `keys_saved` setting). `cmd/tritond`
  opens it with `TD_KEK` or `kek.key`; `server.Config.Keeper` wins over
  `Keys`. An import unlocks the pool's copy (`keys.Unlock`, `Keeper.Held`,
  `Hold`, `Adopt`). `server.RotateKeys` runs `AddMaster`, `saveKeys`,
  `vfs.FS.SwitchKey`, `RewrapKeys` (`meta.Store.Contents`,
  `ReplaceContent`), `resealSecrets`, three snapshots and `Retire`,
  recorded in `key_rotation` and resumed at `Open`. A commit re-wraps its
  file key under the key gate just before it publishes.
- **Private volumes** (ADR-0045): a volume's own key (`volumes.key` in the
  metadata names it) wraps its files' data keys (`crypto.WithKEK`,
  `vfs.FS.keyCtx`); every private volume starts locked, and a locked one
  refuses everything with `vfs.ErrVolumeLocked` (`fs.ErrPermission`).
  `server/private.go` keeps a copy of the key sealed for each holder
  (`volume_keys`; `keys.SealFor`): members -- share access users and NFS
  act-as users -- administrators with a key pair (`users.key`,
  `keys.PasswordKey` from the password), and the keeper's recovery and
  passphrase slots, never the node slot. `privateChanged` brings copies in
  step after users, shares or slots change; a holder who leaves sets
  `volume_key_change:<volume>`, and the next opening runs
  `changeVolumeKey` (new key sealed, `SwitchVolumeKey`,
  `RewrapVolumeKeys`, three snapshots, `RetireVolumeKey`). `signedIn`
  opens volumes at password sign-ins (web, WebDAV, SFTP); `OpenVolume`
  and `LockVolume` back the routes.
- **Service accounts and NFS clients that wait** (ADR-0046): a service
  account is a user with `Service` set, no hash, and a key pair whose
  private half is its token (`keys.NewServiceToken`, `TDSA1-...`); the node
  keeps only the public half (`users.key`). `server/service.go`:
  `CreateServiceAccount`, `NewServiceToken` (deletes its copies and sets
  `volume_key_change` for each volume it held), `ServiceShares` (finds the
  account by its public key, `openAs` for its shares' volumes). Routes:
  `/api/service/*` with a bearer token and no CSRF header (`API.service`).
  `notService` refuses passwords, SMB passwords, S3 keys and the
  administrators' role. A share's `NFSWait` makes `hostGrants` give a
  `vfs.Volume.WaitWhileLocked` handle, whose `ErrVolumeLockedWait`
  `nfs.fsErr` turns into `EAGAIN`: `NFS4ERR_DELAY`, and `NFS3ERR_JUKEBOX`
  from `nfsv3.tryAgain`.
- **The CSI driver** (ADR-0047): `src/cmd/tritondrive-csi`, a Go module
  of its own (`make csi-test`; image target `csi`;
  `deployments/kubernetes`). A node plugin, `csi.tritondrive`, with no
  controller: `NodePublishVolume` calls `POST /api/service/open` with the
  Secret's token, then mounts `server:/share` over NFS 4.2 at the target
  path unless the mount table (`/proc/self/mountinfo`, never a stat)
  has it already. `requiresRepublish` has kubelet call again every 60 to
  90 seconds with the Secret: that reopens the volume after a restart.
  Refusals are gRPC codes kubelet shows as `FailedMount`. Tests: a fake
  TritonDrive and mounter, csi-sanity's identity and node tests, and the
  bench's k8s suite on kind.
- **Tang servers** (ADR-0048): `keys/tang.go` -- `ParseTangAdv` (a JWS
  every listed signing key signed), `TangKey.Thumbprint` (RFC 7638, as
  `tang-show-keys`), `TangBind` and `TangBinding.Recover` (McCallum-Relyea:
  point addition through `crypto/elliptic`, every point checked with
  `crypto/ecdh` first), `TangClient`; `keys/tangtest` is a Tang server for
  tests. `server/tang.go`: the `tang_servers` setting (JSON: id, URL,
  trusted signing keys, the holder's X25519 public key, the binding of its
  private key, the volumes it opens); holder `tang:<id>` in `holdersOf`;
  `tangLoop`, the fourth maintenance loop, asks each server at start and
  every minute -- following `tangd-rotate-keys` through
  `/adv/{thumbprint}`, binding again, or a new key pair if the old exchange
  key is gone -- and opens locked volumes with `openAs`. Routes under
  `/api/tang` and `PUT /api/volumes/{name}/tang`, each change with
  `confirm`. Off unless an administrator adds a server and chooses a
  volume. The bench's recovery suite runs Debian's tang (`test/e2e/tang`).
- **Security levels** (ADR-0049): how the node unlocks after a restart.
  `keys.Keeper.SetWays(level, also, ways)` makes the node's own slots --
  kinds `admin`, `service`, `user`, `tang` (`LocalKind`), each sealed for
  an X25519 public key -- what the level wants, or the key file's slot at
  Automatic, in one write; `RuleError` says why one is refused.
  `Table.Level`, `Also` and `LocalMAC` (`VerifyLocal`) stay on the node;
  `Offline` and an import keep only recovery keys and passphrases. With no
  slot it can open at start the keeper is `Locked()` (its ring refuses
  with `ErrLocked`) until `Unlock` or `UnlockSecret`. `server/security.go`:
  the level comes from `Config.Security` (`ParseSecurity`:
  `TD_SECURITY_LEVEL`, `TD_UNLOCK_ALSO`, `TD_TANG`) or the
  `security_level` setting; `syncWays` runs after people, service accounts
  or Tang servers change; `setWays` asks for a rotation when ways go
  (`key_rotation_wanted`, so a stop finishes it at the next start). Locked:
  `sec.open` false, `lockedLoop` asks the Tang servers every 10 s and
  retries the pool; `afterUnlock` opens the pool and starts what `Open`
  would have. `signedIn` (web, WebDAV, SFTP) unlocks through `unlockAs`,
  and a service account's token in `ServiceShares`; `lockedGrants` gives
  NFS `EAGAIN`, `SMBUsers` none. httpapi: the guard's 503 `node_locked`,
  `POST /api/unlock`, `GET/PUT /api/security`. Web: `pages/Security.tsx`,
  and `Setup`'s level, recovery key and Tang steps and `Locked` in
  `pages/Auth.tsx`.
- **Alerts** (ADR-0050): `internal/alert` sends a `Message` to a
  `Channel` -- email over SMTP (STARTTLS, TLS or none; PLAIN or LOGIN),
  ntfy, or a webhook as JSON, Discord or Slack -- and checks channels in
  plain words (`CheckError`). `server/alerts.go`: channels in the
  `alert_channels` setting, which travels with the pool, kept unsealed so a
  locked node still sends; `alert_state` (problems known, the outbox) and
  `alert_log` (the last 50) are `ownSettings`. A loop checks every minute,
  and at once when `alertsNow` is called: after the locked loop's first
  round (`sec.asked`), after an unlock, and after an account's new
  credentials (`recredential`). `alertConditions` finds what is
  wrong; `problemsNow` sends new problems once they last their wait,
  urgent ones again daily, and "Fixed:"; `deliver` tries each message for
  30 checks. Problems known from before the pool opened and not found
  since are kept for `alertSettle`. Maintenance tasks report through
  `Maintenance.OnRun`. Removing or re-pointing a channel sends it a last
  message (`tellLeaving`). Metrics `node_locked`, `pool_lost_blocks`,
  `account_problem`, `alerts_total`. Routes under `/api/alerts`. Web:
  `pages/Alerts.tsx`, in Settings. The bench's `runner.AlertHook` is a
  webhook in the client container, used by the recovery and losses suites.
- **Users in the web app** (ADR-0051): `server.Login` lets in every user
  with a password, and `UnlockWithPassword` signs in whoever unlocks.
  httpapi's file handlers take a `place`: a volume (`inVolume`,
  `/api/files/{volume}`, administrators as `vfs.System`) or a share
  (`inShare`, `/api/me/files/{share}`, the user's `adapter.Grant`: its
  root, `Writable` and actor). `place.at` resolves inside the root,
  `said` gives errors the share's paths, and listings drop owners for
  shares. `server.ChangePassword` seals the user's `volume_keys` copies
  again for the new key pair in the same transaction -- the current
  password opens the old private key -- ends the other password sessions
  and `forget`s the share password. Web: `Files` takes `share` (route
  `#/my/{share}`), *Browse* on `MyShares`, *Password* in `Settings`. The
  bench's `runner.User` (`SignIn`, `Files`) and `WebAppUser` ("webapp
  user").
- **Changing a volume** (ADR-0052): Layer 1's `MigrateBlocks` and `Share`
  (`redundancy/move.go`); `Migrate` keeps the old shards as former shards
  (`former_shards`), purged by `PurgeFormer` in the compact task after the
  grace. vfs: `SetProfile`, `RenameVolume` and `VolumeBlocks`
  (`vfs/change.go`), the `volumeChanges` overlay for open volumes, and
  `Volume.ID`, by which WebDAV, NFS and S3 keep locks in memory.
  `server/moving.go`: `SetVolumeProfile` checks the room and records
  `volume_moving:<volume>` before the change; `moveLoop` moves each volume
  in passes, flushes the cache before it ends, pauses for daily limits
  (`StoppedLimits`) until the next UTC day, retries other stops every 10
  minutes, and alerts on them (`moving:<volume>`); `Moves` gives the
  `moving` of `GET /api/volumes`. `server/rename.go`: `RenameVolume` saves
  `volume_rename` and the volume key sealed under the new name, renames the
  volume, then `finishRename` moves shares, key copies, `volume_key_change`,
  `volume_moving`, Tang servers' volumes and kept locks' `volume`; `renamed`
  finishes a note at start. `MakeVolumePrivate` (`server/private.go`) makes
  the key and copies, switches with `SwitchVolumeKey` and runs
  `changeVolumeKey` to re-wrap. Web: *Change protection*, *Rename* and
  *Make private* on `pages/Volumes.tsx`'s cards. The bench's
  `runner/volumes.go`.
- **OneDrive** (ADR-0053): `backend/onedrive`, over Microsoft Graph, for
  personal accounts (the `/consumers` authority), in the app's folder
  (`Files.ReadWrite.AppFolder`): 256 folders by a hash of the name, one
  request up to 4 MiB and upload sessions of 10 MiB pieces above it, reads
  through the download address, `permanentDelete` falling back to the
  recycle bin (`backend.Usage.Bin`, `ProviderBin`, the account's `bin`).
  Microsoft replaces the refresh token at each use: the driver's
  `savingSource` hands each new one to `backend.Config.SaveSettings`, which
  `server.saveSettings` keeps only where the account still holds the old
  one. Google's and Microsoft's sign-ins share `server/signin.go` (`signIn`:
  `googleSignIn`, `microsoftSignIn`); Google's routes are unchanged,
  Microsoft's are `/api/accounts/microsoft`,
  `/api/accounts/{name}/microsoft`, `/api/oauth/microsoft/callback` and
  `/api/settings/microsoft`. The app's secret: its expiry from Settings,
  `microsoftSecretAlert` 14 days before, `onedrive.SecretRefused` in a
  refused one's error, and `newSecret` giving a new one to every account,
  each checked (`checkAccount`). Web: *OneDrive sign-in* in
  `pages/Settings.tsx`, `secretRefused` in `trouble.tsx`. cloudsim's
  Microsoft (`cloudsim/microsoft.go`, `onedrive.go`) replaces refresh
  tokens, lapses old ones, replaces the secret and refuses permanent
  deletes (`recycle_only`).
- Not done yet, in rough priority order:
  - **Key slots, what is left** (ADR-0044, ADR-0049): a TPM, two secrets
    needed together (Shamir), a *Lock now* button, disk encryption for the
    data directory.
  - **Kubernetes, what is left** (ADR-0047): volumes a StorageClass makes,
    which needs an administrator's credential in the cluster.
  - **Private volumes, what is left** (ADR-0045): making a private volume
    normal again (ADR-0052 makes a normal one private). SMB calls a locked
    volume's share not found, as Samba cannot enter its folder; access
    denied would need the share's folder to stay visible while locked. Cloud KMS drivers can still register a URI
    scheme; a self-hosted node does not need one.
  - **Users, what is left** (ADR-0051): restores for users; a switch to
    keep one user out of the web app. Wrong passwords are limited by
    ADR-0057, which refuses the guesser rather than locking the account.
  - **OneDrive, what is left** (ADR-0053): checking four things against a
    real personal account -- whether an upload makes a missing folder,
    whether `permanentDelete` works on free accounts, whether *used*
    includes the recycle bin, and how big a one-request upload may be;
    work and school accounts; a certificate instead of a client secret.
  - A **server database driver** (PostgreSQL) and what multi-node needs
    beyond it: shared per-file locks, cache coherence, one maintenance
    leader (ADR-0016), and nodes telling each other of changes, since each
    keeps its answers to share requests until one (ADR-0039). Prepared
    statements cover autocommit queries and the hot reads inside
    transactions; write transactions still parse theirs. SQLite re-prepares a statement when a parameter outside the
    terms its plan looks up by changes between 0 or 1 and another value:
    hot queries keep every parameter in a looked-up term (ADR-0039).
  - S3: part copies (UploadPartCopy) that share the source's blocks,
    keeping uploads' checksums to return later (ADR-0032); multipart
    uploads whose parts differ in size, or are not completed 1 to n, are
    still copied (ADR-0035).
  - `tritonctl`, tracing, provider logout (RP-initiated). `config` is
    unused: the daemon reads `TD_*` environment variables.
  - Measuring against real providers as people will use them: the memory
    provider now models latency and a shared download line (ADR-0023), but
    not upload bandwidth, throttling or the variance of a real account.

## Building and testing

Everything runs in Docker; no local Go is needed. From the repository root:

```bash
docker compose -f build/docker/compose.test.yaml run --rm test           # Go: what CI runs
docker compose -f build/docker/compose.test.yaml run --rm shares         # FUSE and Samba (root, /dev/fuse)
docker compose -f build/docker/compose.test.yaml run --rm web            # web app: tsc, vitest, build
docker compose -f build/docker/compose.test.yaml run --rm disks          # NVMe/TCP with Linux's own client (nvme-tcp loaded in the Docker host)
docker compose -f build/docker/compose.test.yaml run --rm -w /src/src/cmd/tritondrive-csi test \
  go test -race -count=1 ./...                                            # the CSI driver alone (make check runs it too)
docker compose -f build/docker/compose.test.yaml run --rm test \
  go test -race -count=1 -v ./src/internal/blockstore/...                 # Layer 1 only
docker compose -f deployments/compose.yaml up --build                    # run a node on :8080
sh test/e2e/run.sh smoke                                                 # the end-to-end bench (make e2e-smoke)
sh test/e2e/run.sh files                                                 # files written over one protocol, read over the others (make e2e-files)
E2E_SCALE=0.05 sh test/e2e/run.sh speed                                  # speed and browsing, quick (make e2e-speed: under two hours)
sh test/e2e/run.sh pool                                                  # rebalancing and daily limits on Drive accounts that fill up (make e2e-pool: about five minutes)
sh test/e2e/run.sh k8s                                                   # the CSI driver in a kind cluster (make e2e-k8s: about ten minutes)
sh test/e2e/run.sh conformance                                           # the S3, Drive and OneDrive drivers against cloudsim
```

The end-to-end bench (`test/e2e/`, its README and PLAN.md) is a Go module
of its own: TritonDrive from the outside, a container built from the
checkout, cloudsim's simulated accounts (S3 on an embedded versitygw over
its file-system backend; Google Drive and Google's OAuth, OneDrive and
Microsoft's sign-in, served for their own host names from a test CA; disks as folders; every condition,
outage and data fault through its control API and `cloudsim` command), and
a privileged client container running the scenarios with real clients. Keep
it free of TritonDrive's imports. The client has Docker's socket so the
runner can restart TritonDrive with an empty cache for cold reads; it
touches only the bench project's containers. Speed figures are measured,
not asserted: only a wrong byte or an error fails a scenario. The drivers' `TestCloudsim` tests are the
other direction: TritonDrive's tests against cloudsim, through
`backendtest.Cloudsim`, skipped without `TD_CLOUDSIM`. Its unit tests and a
build run without a bench:
`docker compose -f build/docker/compose.test.yaml run --rm -w /src/test/e2e
test sh -c 'go vet ./... && go test -race ./cloudsim/'`.

CI is the *Test and release* workflow (`.github/workflows/ci.yml`). Its
jobs run at once: `make check` split up (format and vet; the unit tests
in four parts with `make test-part PART=<n> PARTS=4`, part 1 being
`./src/internal/server/...`; `test-writelog`; `csi-test`), the `shares`,
`disks` and `web` services, the bench's smoke and files suites, and the runtime images
(`runtime`, and `runtime-smb` with tags ending in `-smb`), each built for
linux/amd64 and linux/arm64 and smoke-tested. Every push to `master` that
passes is a release: the *Release* job publishes the images from the build
cache as the next `VERSION_MAJOR.VERSION_MINOR.<patch>` (set at the top of
`ci.yml`), to `ghcr.io/tritonnetlabs/tritondrive`, to Docker Hub when the
`DOCKERHUB_USERNAME`/`DOCKERHUB_TOKEN` secrets exist, and as a GitHub
release with its tag. The *Weekly long tests* workflow
(`.github/workflows/bench.yml`) runs the bench's other suites (not speed)
at once (`docs/operations/releasing.md`). Bench reports are kept without
`bench.json`, which holds the bench's passwords. Actions are pinned to
commit SHAs; lint the workflows with
`docker run --rm -v "$PWD:/repo" -w /repo rhysd/actionlint:1.7.12`.
`test/README.md` maps every test package to what it proves.

Tooling notes:

- Go ≥ 1.26 (the image uses 1.27). Dependencies: `klauspost/reedsolomon`,
  `modernc.org/sqlite` (pure Go: keep the daemon cgo-free and static);
  `hanwen/go-fuse` (pure Go) and go-nfs (forked in, Apache-2.0) for shares;
  `rsc.io/qr` (pure Go, BSD) for the second step's QR code.
- **The FUSE mount and its own process**: tritond serves the mount, so it
  must never touch it itself, nor start a program whose working directory
  is inside it (os/exec's `Dir`): until that program starts, the FUSE
  server it waits for is busy starting it, and the process wedges in the
  kernel. The `/dev/fuse` descriptor is marked close-on-exec after mounting
  (go-fuse does not), or smbd would inherit it and hang on a dead mount.
- Sources must stay LF (`.gitattributes`); gofmt runs in CI.
- `.gitignore` starts with the Visual Studio template, which ignores folders
  like `log/`, `debug/`, `out/` and `bin/` anywhere. The block at its end
  re-includes those names under `src/` and `test/` so Go packages are never
  silently dropped; keep it when editing the file. Check with
  `git check-ignore -v <path>`.
- On Windows, run docker from WSL or Git Bash. In Git Bash prefix with
  `MSYS_NO_PATHCONV=1` when passing container paths. Windows PowerShell 5.1
  mangles nested quotes in `sh -c '...'` arguments.
- Before declaring a change done: run the full suite, and for concurrency
  changes stress it (`-race -count=10 -cpu=1,2,8`). A flaky test is a bug.
- Tests that span layers live in `src/internal/e2e`. Every new scenario in a
  layer spec gets a named test, listed in that spec's matrix.
- Experiments that modify code (mutation testing, scratch builds) must run on
  a copy against a **read-only** mount of the repository
  (`docker run -v <repo>:/src:ro ...`), never in the bind-mounted checkout.
  A script that edits files must stop on the first error (`set -eu`).
- Web app: Node 24 in Docker (`node:24-bookworm-slim`), dependencies in a
  named volume. `npm run build` writes into `src/internal/webui/dist`
  (gitignored except `.keep`, which the Vite config restores); Go builds
  without it serve a placeholder page. Commit `web/package-lock.json`.
- Tests above Layer 2 use `vfs/vfstest` (in-memory pool and filesystem) and
  `adapter/adaptertest` (a fixed user directory); server tests use `folder`
  accounts in temporary directories and bcrypt's minimum cost.

## Rules that are not negotiable

1. **Each layer talks only to the one directly below it.** Adapters never
   reach past the VFS; nothing above Layer 1 touches a backend.
2. **Nothing below Layer 2 ever holds plaintext.** The cache holds ciphertext
   (ADR-0004). `e2e.TestNoPlaintextBelowLayer2` checks it.
3. **Blocks are immutable and content-addressed.** Never add an operation that
   changes a block's bytes in place.
4. **Metadata is written last.** Data first, then the record that points at
   it; a crash may leave garbage, never a dangling pointer.
5. **Layer 1 never touches objects outside its pool prefix** `td/<pool-id>/`.
6. **Failure domains are configuration**; placement never puts two shards of
   a stripe in one domain.
7. **Every BlockStore runs `blockstoretest.Run`; every provider driver runs
   `backendtest.Run`.** New implementations do not merge without them.
8. Significant decisions get an ADR in `docs/architecture/adr/` (immutable;
   supersede rather than edit).
9. **Never seal two different plaintexts under the same key and nonce.**
   Every block write draws a fresh salt (ADR-0010); never derive a block key
   without one. The known-answer test freezes the construction.
10. **Block references change only inside a metadata transaction** that also
    decides them (ADR-0013). Never delete a released block before its grace
    period; never compute a delete's block list outside the transaction.
11. **Adapters ask the control plane on every request** (`adapter.Directory`;
    `HostDirectory` by client address for NFS; `SMBDirectory` by Unix user id
    for the FUSE mount) and map paths with `Grant.Path`; adapters never cache
    grants, never join paths by hand. The control plane keeps its answers
    only until the next change (`server.accessCache`, ADR-0039): every write
    to the system database goes through `Server.update`, and every change to
    volumes or the pool's filesystem calls `access.changed`.
12. **Secrets are sealed before they are stored** (ADR-0012). Never log or
    return provider credentials; account details show only non-secret
    fields. Mutating API requests require the `X-TritonDrive: 1` header.
    The one exception is alert destinations' secrets (ADR-0050), kept
    unsealed so a locked node can still say so; they are never returned
    either.
13. **File content is never compressed** (ADR-0019). Providers see object
    sizes; compressed sizes would reveal the plaintext's compressibility.
    Frames and blocks keep fixed sizes. Revisit only through a new ADR.
14. **Inode ids, user and group ids and ACL ids are never reused**
    (ADR-0020, ADR-0026). NFS clients keep inode ids in file handles,
    Samba sessions act as a user id, owners and ACL entries name user and
    group ids, and readers keep decoded ACLs by id: a reused id would hand
    one file, or one person's access, to another. Every namespace driver
    passes `metatest` InodeIDsAreNeverReused and Owners.
15. **A record a volume snapshot can see is kept before it changes**
    (ADR-0021). Every write path in a namespace driver -- content,
    attributes, renames, entries added to a directory, deletes -- first
    keeps the old record in the history with its block references
    (`sqlitemeta`'s `preserve`); a new write path that skips it silently
    rewrites the past. Names too (ADR-0025): a name goes through
    `dropName`, which keeps it in `names_history`, and a change to an
    inode's names goes through `changed`, which keeps the record and counts
    its names again. Snapshots are never deleted to free space, and a
    locked one never before its lock runs out.
16. **Layers above Layer 1 never see a pack, and a pack never goes while it
    holds a piece** (ADR-0022). `ListBlocks` lists pieces, not packs;
    `Delete` of a pack id is refused; a pack is retired when its last piece
    goes and purged only after the grace released blocks get (ADR-0013).
    A metadata snapshot flushes the cache first, so it never names a block
    still waiting on local disk.
17. **Fetching ahead is optional and never waits** (ADR-0023). Blocks
    handed up with a read are kept only if their lock is free (`TryLock`)
    and they match their id; fetches over `PrefetchLimit` are dropped, not
    queued. A `crypto.ReadAhead` must be closed when its reader goes --
    `vfs.File` closes it on Close, Abort and every commit -- or its
    fetches run on until the cache closes.
18. **Nothing follows a symbolic link but `Volume.Resolve`** (ADR-0024).
    `vfs` path operations treat a link as itself; an adapter whose clients
    do not resolve links (SFTP, WebDAV, the web application) resolves the
    client's path with `Resolve`, rooted at the share's folder, before any
    other call, and never joins a link's target onto a path by itself.
    `Resolve` refuses absolute targets and any climb above the root.
19. **Every `vfs` call says who asks** (ADR-0026). Adapters pass the
    grant's actor (`Grant.Context`); the server's own work and the web
    app's administrators pass `vfs.System`. A context with no actor acts
    as nobody, so a forgotten one can only refuse, never let in. Only
    `vfs.System` skips permission checks; a new `Volume` operation checks
    the rights it needs (`Volume.allow`) and makes inodes with
    `newInode`, so they are born with their owner and inherited ACL.
20. **A lock binds every protocol but its own** (ADR-0028). An adapter
    stamps its grants with its protocol (`adapter.Through`) and does its
    reads, writes, renames and deletes through `vfs`, which checks them
    against other protocols' locks; a protocol's own server decides among
    its own clients. A new `Volume` operation that changes or removes a
    file checks the locks (`filelocks.check`, `mayRemove`) and tells of
    the change (`tell`); the mount never acts on the changes it made
    itself.
21. **The mount answers its own replays, and nothing else, as made**
    (ADR-0030). Only calls from the replaying thread (`replays.thread`)
    get a replay's answers, and only for the names being replayed; the
    handlers that answer them (`Lookup`, `Create`, `Mkdir`, `Symlink`,
    `Unlink`, `Rmdir`, `Rename`, `Setattr`) do nothing else for them. A new
    handler that changes a name answers a replay before it resolves its
    grant. Everything else the thread asks is root's asking, which only
    looks: never give root a writable grant.
22. **NFSv3 and NFSv4 are one server** (ADR-0031). A handle either gives
    names the same thing to the other (`encodeHandle`,
    `encodeSnapshotHandle`; the pseudo-root's is NFSv4's own); both check
    the client's address on every request, write through the same open
    files, and lock as protocol "nfs", so their clients bind each other.
    An NFSv4 lock owner is `nfsv4.LockOwnerOf` the client's and the lock
    owner's names, which outlive restarts: never derive it from anything a
    restart changes (client ids, stateids, connections).
23. **Every change is told before its call returns** (ADR-0039). A `Volume`
    operation that changes anything a listing shows -- a name, attributes,
    extended attributes, an owner, an ACL, content -- tells of it (`tell`)
    with the inode and the directory entry it changed, before it returns.
    The mount's folders are kept until a change spoils them
    (`vfs.Folder.Spoiled`): a change not told leaves them answering as
    before it, while they are in use.

## Where knowledge lives

| Question | Read |
| --- | --- |
| How the layers fit | `docs/architecture/README.md` and `layers.svg` |
| What Layer 1 must do and how | `docs/architecture/layer1.md` |
| What Layer 2 must do, its threat model, which test covers each scenario | `docs/architecture/layer2.md` |
| Volumes, files, block lifetime, shares | `docs/architecture/layer3.md` |
| Control plane, API, web app, redundancy profiles | `docs/architecture/layer4.md` |
| Why a decision was made | `docs/architecture/adr/` |
| What is planned but not started, with its choices so far | `docs/architecture/planned.md` |
| What happened in past working sessions | `docs/history/` |
| How to run things | `README.md`, `test/README.md`, `build/docker/README.md`, `docs/operations/README.md` |
| Which storage services work, their free tiers and limits | `docs/operations/providers.md` |
| Daemon configuration | `configs/tritond.env.example` (the HCL file is a sketch of a future config file) |

## Working agreements with the maintainer

- Present a plan for multi-part work with real design choices before coding,
  unless asked to go ahead.
- Everything must run in Docker and in GitHub Actions.
- Provider integrations are plugins: one package implementing
  `backend.Backend`, registered by name (ADR-0006).
- At the end of a substantial session, add a dated record to `docs/history/`
  and update this file if status or rules changed.
