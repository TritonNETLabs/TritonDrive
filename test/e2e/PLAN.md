# End-to-end test bench: plan

**Status:** accepted, 2026-11-28, with the recommended decisions. S3 comes
first. cloudsim's S3 accounts embed versitygw, the S3 gateway TritonDrive's
own S3 server is built on (ADR-0032, decided 2026-11-29). **Phases 1 to 3
are built** (2026-11-29): `make e2e-smoke` runs every protocol against
cloudsim's S3, Drive and disk accounts, `make e2e-conformance` runs
TritonDrive's drivers against it, and `make e2e-speed` measures every
client, with the first baseline in `baselines/speed.json`; all pass.
[README.md](README.md) says how to run them. Phases 4 to 6 are not started.

## Goal

Test TritonDrive the way people use it, from the client side:

- **Real clients** over every protocol it serves: the Linux kernel's SMB and
  NFS clients, WebDAV and SFTP clients, and the web app's API.
- **A real TritonDrive container**, built from this checkout.
- **Simulated cloud accounts**: several of each provider at once, with
  latency, bandwidth limits, errors, throttling and lost or damaged data,
  changed while tests run.

It measures what a person notices: how fast files go up and come back, how
fast folders list, how long until data is safe in the clouds, and whether
files survive what the clouds do to them.

Everything for it lives in `test/e2e/`: the bench, the simulator, the clients,
the scenarios, the runner, baselines and this plan. Reports go to
`test/e2e/reports/`, which is not committed.

## The bench

```
  client containers                    TritonDrive container               cloudsim container
 +-------------------+  SMB, NFS,     +--------------------+  S3, Drive,  +----------------------+
 | kernel SMB, NFS   |  WebDAV, SFTP, | tritond (Samba     |  OAuth,      | gateway: conditions  |
 | mounts, smbclient,| ---- HTTP ---> | image), data on a  | ------------>| and faults per       |
 | davfs2, rclone,   |                | fresh volume, key  |   (TLS)      | account              |
 | sftp, curl, fio   |                | from a file        |              | S3 face   Drive face |
 |                   |                +--------------------+              | OAuth     disks      |
 | runner (Go)       |-- admin API and /metrics --^                       | object store         |
 |                   |-- control API -------------------------------------->                      |
 +-------------------+                                                    +----------------------+
```

- **TritonDrive** runs the Samba image (SMB and NFS) built from the
  checkout, on a fresh data volume per run. It is set up only through its own
  admin API: an administrator, the simulated accounts, the pool, volumes,
  shares and users. Nothing reaches inside it.
- **cloudsim** is one container serving every simulated account.
- **Clients** are privileged Linux containers that mount and use the shares
  the way a person's machine would. Several can run at once.
- **The runner** runs in a client container. It bootstraps TritonDrive,
  drives the clients, tells cloudsim what to do to the accounts, and writes
  the report.

## cloudsim, the cloud simulator

**Accounts** come from a topology file, so one bench can have five Google
Drives, three S3 buckets and two local disks:

```yaml
accounts:
  - kind: drive        # Google Drive
    count: 5
    quota: 15GiB
    conditions: { latency: 80ms, jitter: 20ms, up: 20Mbit, down: 100Mbit }
  - kind: s3
    count: 3
    conditions: { latency: 40ms }
  - kind: disk         # TritonDrive's folder provider, on a volume cloudsim can damage
    count: 2
```

Each account has its own credentials, quota and conditions.

**Providers it speaks:**

- **S3**: an embedded [versitygw](https://github.com/versity/versitygw)
  (ADR-0032), one gateway for every S3 account, each with its own access
  key and bucket, over cloudsim's store.
  - It answers everything TritonDrive's S3 client (minio-go) sends: signed
    PUT, ranged GET, HEAD, DELETE and paged LIST, with S3's own error
    responses (NoSuchKey, SlowDown, InternalError, AccessDenied, quota).
  - Conditions go in as a request middleware, which writes S3's error
    responses itself. Data faults act on the store.
- **Google Drive**: the Drive v3 calls TritonDrive makes (`about`, `files`
  list, get and delete; multipart and resumable uploads; the `appDataFolder`
  space). Also Google's OAuth sign-in, token exchange and refresh (with
  short-lived access tokens, so refresh is exercised), list pages, quota, and
  Drive's errors (rateLimitExceeded, userRateLimitExceeded, 429,
  storageQuotaExceeded, invalid_grant, 5xx).
- **Disks**: folders on volumes, for TritonDrive's folder provider.

No Google Drive emulator exists, so that one is written here. It starts from
the fake Drive in TritonDrive's own provider tests.

**Conditions**, per account, changeable at any moment:

- **Network:** latency and jitter per request, upload and download
  bandwidth, connection resets mid-transfer, requests that hang.
- **Errors:** a rate of errors by kind: 5xx, timeouts, and throttling (429,
  403 rate limits, SlowDown, with or without Retry-After).
- **Limits:** request quotas (Drive's per-user requests per minute, its daily
  upload cap) and storage quota.
- **Outages:** refused or hanging connections for a while.
- **Credentials:** revoked (Drive's invalid_grant, S3's InvalidAccessKeyId).

**Data faults**, on demand:
- delete objects: all of them, N, a percentage, or those written in a time window
- corrupt bytes
- truncate
- serve an older version
- wipe an account

**Control**: an HTTP API and a `cloudsim` command, for example:

```
cloudsim set drive-2 latency=500ms jitter=100ms
cloudsim outage s3-1 2m hang
cloudsim set drive-1 throttle=0.3 retry_after=5s
cloudsim delete drive-3 10%
cloudsim corrupt s3-2 5
```

**It also reports what happened**: requests, bytes and injected faults per
account, from its API and as Prometheus metrics. So a report can say "the
5,000 small files took 1,210 requests to the clouds".

**Checking it against reality.** TritonDrive's own provider conformance
suite (`backendtest`) runs against every face of cloudsim. An optional
calibration run on real accounts records real latency and throttling, for
the conditions to copy.

## Clients

One client image (Debian) with:

| Protocol | Clients |
| --- | --- |
| SMB | kernel `mount -t cifs` (SMB3, encrypted), `smbclient` |
| NFS | kernel `mount -t nfs` at 4.2, 4.1 and 3 (with and without `nolock`) |
| WebDAV | `davfs2` (a mount), `rclone`, `curl` |
| SFTP | OpenSSH `sftp`, `rclone` |
| S3 | the AWS CLI, `rclone`, `s5cmd`, MinIO's `mc`, once TritonDrive serves S3 (ADR-0032) |
| Disks | the kernel's NVMe/TCP client with `nvme-cli`, a disk formatted ext4 (ADR-0056); needs `nvme-tcp` in the Docker host's kernel |
| Web app | its HTTP API, as the web app calls it, from other addresses through `X-Forwarded-For` for sign-in protection (ADR-0057), with the runner as the authenticator app for the second step (ADR-0058), the activity log and its CSV download (ADR-0059), the file browser's trash, uploads in pieces, zips and search (ADR-0060), copies and thumbnails (ADR-0062), and public links opened with no session (ADR-0061); a real browser (Playwright) later |

Also `fio` for throughput and latency on mounts, `attr`, `nfs4-acl-tools`,
and the runner. The containers are privileged for kernel mounts, with
`/dev/fuse` for davfs2. The kernel under Docker Desktop has CIFS, NFS 4.2
and FUSE; checked.

Not covered: Windows' and macOS's own clients, which can't run in a
container. A VM-based runner could add them later. TritonDrive serves SFTP,
not FTP.

## The runner

- Written in Go, in a module of its own (`test/e2e/go.mod`), so the bench never
  imports TritonDrive's code. It tests the product from outside.
- **Scenarios** are Go tests, each with a literal, searchable name, grouped
  by what they check.
- **Bootstrap** creates a fresh administrator per run, with a generated
  password kept only in the run's directory, then the accounts (Drive ones
  through the OAuth flow, as a person would), the pool, volumes, shares and
  users.
- **Every file** written is recorded with its SHA-256, so every read, after
  whatever faults, is checked byte for byte.
- **Measurements:**
  - throughput (MB/s and files/s) and per-operation latency (p50, p95,
    p99), from the client side
  - TritonDrive's own `/metrics`
  - cloudsim's counters

## Scenarios

Each group runs over every protocol it applies to.

**Uploads and downloads**
- A large file (1 GiB) written and read back: cold (nothing cached) and warm.
- Many small files (10,000 of 20 KiB): files per second each way, and how
  long until all of them are on the clouds, not only acknowledged.
- Mixed random reads and writes (`fio`).
- All of it under latency profiles: LAN (5 ms), regional (50 ms), far
  (200 ms), and capped bandwidth.

**Browsing**
- Listing folders of 100, 1,000 and 10,000 entries.
- Walking a tree of 100,000 files (`find`, `ls -lR`, `rsync --dry-run`).
- Opening the first bytes of many files, as a thumbnail view does.
- The web app's folder listing.
- How long a file written over one protocol takes to show over another.

**Losses and recovery**
- Shards deleted within what the profile tolerates: every file still reads
  correctly. Measured: how long repair takes, and how much slower reads are
  while degraded.
- A whole account wiped: the same, then repair rebuilding it.
- More lost than tolerated: the files affected fail with an error, every
  other file reads, nothing is silently wrong, and the pool page says why.
- Bytes corrupted: caught, read from the other copies, repaired.
- An account down during uploads: writes go on, and the backlog goes up when
  it's back.
- Throttling storms: TritonDrive backs off and finishes. Measured: how much
  slower.
- An account full, and an account whose credentials were revoked.
- TritonDrive killed mid-upload and started again: acknowledged files are
  there, and clients reconnect (SMB) or reclaim their locks (NFSv4).
- Disaster recovery: the master key rotated, then TritonDrive's volume
  destroyed; a new container imports the pool from the clouds with a
  recovery key made before the rotation, and every file checks out.

**Across protocols**
- A file written over each protocol is read back over every other.
- Locks bind across protocols.
- Snapshots show in each share's hidden folder.

**Many clients**
- Several clients at once, each with several streams.

**The pool's space** (ADR-0037; the pool suite, added 2026-11-30)
- Rebalancing after an account is added or grows, within daily limits,
  and automatically between ticked accounts, on Drive accounts small
  enough to fill.
- Daily limits, Google's and TritonDrive's own, and each account's daily
  traffic against what its cloud counted (in the smoke suite).

**Soak** (manual)
- Hours of mixed work with faults now and then, watching TritonDrive's
  memory and goroutines.

## Running it

```
make e2e-smoke    # minutes: a little data, every protocol, a few faults
make e2e-full     # an hour or two: the scenarios above, gigabytes
make e2e-soak     # hours; manual
```

- Each run writes `test/e2e/reports/<time>/`:
  - `results.json`
  - `summary.md`
  - the logs of TritonDrive, cloudsim and the clients
- A failed check fails the run: a wrong byte, a lost file, an error where
  none should be.
- Speeds are compared with a committed baseline per profile
  (`test/e2e/baselines/`), with a tolerance. Falling below it is reported, and
  can be made to fail the run once the numbers have settled.

## Layout

```
test/e2e/
  PLAN.md             this plan
  README.md           how to run it
  go.mod              the bench's own module
  compose.yaml        tritond, cloudsim, clients
  run.sh              one run, from a fresh bench to the report
  topologies/         account topologies (smoke.yaml, ...)
  cloudsim/           the simulator: store, S3, Drive, OAuth, disks,
                      conditions, faults, control API
  cmd/cloudsim/       its server and command
  client/             the client image (Dockerfile)
  runner/             bootstrap, protocol drivers, measurement, reports
  scenarios/          the scenarios, as Go tests
  baselines/          committed speed baselines
  reports/            run output (not committed)
```

## Phases

Each phase ends with something that runs.

1. **The bench, S3 first** (medium).
   - The module, compose file, client image and runner bootstrap.
   - cloudsim with S3 (embedded versitygw) and disks, conditions limited
     to latency.
   - One smoke scenario per protocol (write, read, compare), with a report.

   TritonDrive's own S3 server (ADR-0032) is a separate piece, on the same
   gateway. Its S3 clients join the smoke scenarios when it lands.

   **Built** (2026-11-29). cloudsim serves the S3 accounts on versitygw's
   own file-system backend, so every object is a plain file the data faults
   of phase 2 can act on, and its control API and `cloudsim set` change
   latency. The smoke scenarios cover the web app's API, WebDAV (curl),
   SFTP (OpenSSH), SMB (the kernel and smbclient), NFS 4.2, 4.1 and 3 (the
   kernel), and S3 (the AWS CLI and rclone), and check the data reached
   every cloud account. Each also measures how long its files take to read
   whole through the web app. The first runs found that the kernel's SMB
   client makes TritonDrive wait about a second after it closes a file,
   while every other client takes milliseconds: Linux's deferred close
   keeps the file open on the server.
   Left for later phases: davfs2, rclone over WebDAV and SFTP, s5cmd and
   mc, and NFSv3 with locks (the client container runs no rpc.statd).
2. **cloudsim complete** (large).
   - Google Drive and OAuth.
   - The topology file.
   - Every condition and data fault, the counters and the command.
   - `backendtest` passing against it.

   **Built** (2026-11-29). Every account's requests pass one fault layer,
   whatever the provider, which answers in the provider's own words; S3
   goes through it as a proxy in front of versitygw. Google Drive and its
   OAuth are written here and served over TLS for Google's own host names,
   which the compose file points at cloudsim, from a test CA TritonDrive and
   the client trust: TritonDrive reaches it as it reaches Google, and the
   runner adds Drive accounts through TritonDrive's real sign-in. Every
   condition above is in, plus Drive's daily upload cap; data faults act
   silently on the stored files; requests, bytes and faults are counted per
   account and served as Prometheus metrics; `cloudsim` drives it all. The
   conformance suite (`make e2e-conformance`) runs TritonDrive's S3 and
   Drive drivers against it: `backendtest`, the sign-in, and the error each
   fault becomes. Google's token endpoint takes only an account's latency
   and state, not the error and throttle rates: the Drive driver reports a
   4xx from it, a 429 included, as refused credentials, so a throttled
   token endpoint would look like a revoked account (a finding for phase 4).
   The daily upload cap counts a UTC day, not Google's own window.
3. **Speed** (medium). The upload, download, browsing and many-client
   scenarios, with `fio` jobs and the first baselines.

   **Built** (2026-11-29). 59 scenarios over thirteen clients -- davfs2
   and rclone over WebDAV and SFTP joined -- on a topology of seven cloud
   accounts and no disks, so the clouds show in every read. Cold reads
   restart TritonDrive with an emptied cache, through Docker's socket in
   the client container, which phase 4 can use to kill it and to destroy
   its volume. Each measure records the clouds' requests and bytes, so a
   cold read is seen to come from the clouds. The cross-protocol scenarios
   use a second share with SMB caching off; on a share that allows it,
   Linux's SMB client never sees another protocol's change while it reads
   the file again within a second. The first full run took 1 h 44 min and
   is the baseline. It found, for TritonDrive:
   - **Writes that are not one sequential stream cost far more upload.**
     Blocks go to the clouds before a write is acknowledged, so a block
     written in pieces goes up more than once. A 1 GiB file sent 1.5 GiB
     to the clouds from sequential clients, but 3.2 GiB from NFS 4.1 and
     4.2 (at half the speed), 2.3 GiB and 252 MiB read back from the SMB
     kernel client, and 3.0 GiB and 1 GiB read back from the AWS CLI's
     multipart upload. Random 4 KiB writes managed 15 to 27 a second, 1 to
     2.5 s each, uploading 6 to 8.5 GiB in 30 s.
   - **Creating a file over SMB lists its folder** (Samba's search for a
     name differing only in case): at 4,400 files, 1.4 files a second.
     The SMB small-file scenarios were skipped by default until that was
     settled.
   - **Concurrent cold reads of small files fetch packs repeatedly.** The
     AWS CLI downloaded 1.2 GiB to read 196 MiB of small files; readers
     taking one file at a time downloaded 196 MiB.
   - **A thumbnail costs the whole file:** the first 64 KiB of 1,000 files
     of 256 KiB downloaded 267 MiB.
   - Smaller: SMB lists 10,000 files in 26 s against NFS 4's 1.8 s;
     random 4 KiB reads reach 2,400 to 3,900 IOPS over NFS and 48,000
     over SMB; nothing is in the clouds sooner than about 5 s after the
     last write, the time small blocks wait for their pack.

   **Fixed** (2026-11-29): ADR-0033 to 0036. The run after the fixes,
   `20261129-093537-speed`, is the baseline now: 63 scenarios, the SMB
   small-file ones and SMB on a share with caching off among them, in
   2 h 20 min.
   - 1 GiB written uploads 1.5 GiB from sequential and S3 clients, the AWS
     CLI and rclone downloading nothing and writing at 52 MiB/s instead of
     31 to 36; 1.7 to 2.3 GiB from NFS 4.1 and 4.2, 2.0 GiB from the SMB
     kernel client. fio's random writes upload 3.2 to 4.2 GiB in 30 s.
   - SMB creates 10,000 files at 21 a second (smbclient 37).
   - Concurrent cold reads of 196 MiB of small files download 197 to 206
     MiB; a thumbnail's first 64 KiB costs its frame, 75 MiB for 1,000
     files of 3 MB, unless the client reads ahead (the SMB kernel client
     fetched 973 MiB).
   - Still open: listing 10,000 files over SMB takes 27 s.
4. **Losses and recovery** (medium to large). Every loss, outage, crash and
   disaster-recovery scenario, with integrity checks.

   **Built** (2026-12-01). Two suites, `losses` (ten scenarios) and
   `recovery` (one), on seven accounts -- three S3, two Drive, two disks --
   and the parity profile. Every losses scenario reads back, cold, a data
   set of 322 files (194 MiB), and a file read back is right, failed with
   an error, or wrong; nothing was ever wrong. The runner kills TritonDrive
   with no shutdown, and empties its data directory for a new machine,
   through Docker's socket. What held from the first run: half an
   account's shards deleted, an account wiped, a third of one's shards
   corrupted and a sixth cut short -- every file read, scrubs found the
   rest, repairs put it back; a throttling storm; TritonDrive killed while
   WebDAV, S3 and NFS 4.2 wrote, every acknowledged file right after, the
   SMB mount back, the NFS client's lock reclaimed; two accounts losing
   the same window, every protocol failing the same 7 of 90 files, none
   wrong; and the recovery: imported from the clouds with the key, every
   file of the snapshot right, the ones after it gone and their blocks
   deleted. (ADR-0066, 2026-12-14, brings those back: changes reach the
   clouds within seconds, and the import applies them. The recovery suite
   now expects them, and `TestRecoveryLostMidCopy` loses the machine in
   the middle of a copy. ADR-0067, 2026-12-15, makes a finished save wait
   for the clouds: that scenario now expects every file the copy finished.) It found, for TritonDrive
   (`20261201-111314-losses`):
   - **An account that stops answering stalled writes.** With `s3-2`
     taking requests and sending nothing back, 40 files of 1 MiB took 301
     s against 0.45, the slowest a minute each, and the pool page said
     healthy.
   - **A full account was not named**: the pool said attention, no
     account said why.
   - **Revoked credentials did not show**, S3's and Google's alike, and
     placement kept choosing the account.
   - **Lost blocks did not show**: with 7 files unreadable, the pool page
     said "healthy, 0 of 367 blocks degraded".

   **Fixed** (2026-12-02): ADR-0040 and ADR-0041. Writes with `s3-2` not
   answering take 20.6 s, one no-answer wait, and the page says at once it
   does not answer; full and refusing accounts say so on their cards; the
   pool's health is "lost" and the page lists exactly the files that
   failed. Google's token endpoint's 429 is throttling now, not refused
   credentials (phase 2's finding). In a throttling storm a write failed
   in 2 of 6 runs: a shard refused for rate through its retries rests its
   account (ADR-0037), and with several resting it had nowhere to go. Such
   a shard is now left for repair, as a resting account's is; no write
   failed in the 4 runs after. (ADR-0065, 2026-12-14, ends that: the
   write now waits for the first such rest to end, up to 45 s, and stores
   the block whole, or fails.) Those runs reached the storm's reads, and
   in 2 of them 1 of 322 files was cut short: a block's read gave up when
   two of its three shards stayed throttled through their four tries
   each. A read held up only by refusals for rate now waits and asks
   again, for up to 30 s (2026-12-03); in 6 storm runs after, none
   failed, and in 3 of them one block's read waited and was answered.
   A Drive account in the pool could not be signed in again (ADR-0041),
   and cloudsim gave a revoked grant back, as Google does not: cloudsim
   now keeps Google's revocations and replaces S3 keys, and ADR-0042
   signs a Drive account in again and gives an S3 account its new key
   (2026-12-03); both revoked scenarios check it.
5. **Reports and running** (small to medium).
   - Baseline comparison and the `make` targets.
   - Docs: `test/e2e/README.md`, and entries in `test/README.md` and AGENTS.md.
6. **Later, if wanted:**
   - the soak test
   - a smoke run in CI -- done 2026-12-09: smoke gates every release in
     *Test and release* (`.github/workflows/ci.yml`); pool, losses,
     recovery, k8s and conformance run weekly in *Weekly long tests*
     (`bench.yml`)
   - a calibration run on real accounts
   - a real browser for the web app
   - a Kubernetes variant of the bench
   - Windows and macOS clients on VMs

Altogether this is large, one of the biggest pieces so far. Phases 1 and 2
are most of it.

## Decisions

| # | Decision | Recommended | Alternative |
| --- | --- | --- | --- |
| 1 | **S3 in cloudsim** | **Decided 2026-11-29:** an embedded versitygw over cloudsim's own store, the gateway TritonDrive's S3 server uses (ADR-0032). Real S3 behaviour, faults by middleware and on the store, nothing to install, checked with `backendtest` and minio-go | A separate S3 server (MinIO, SeaweedFS) behind cloudsim's gateway: faults inside the data are harder, and MinIO's community builds have changed hands and terms |
| 2 | **Pointing TritonDrive's Google Drive at cloudsim** | Interception: inside the bench, Google's hostnames resolve to cloudsim, which holds certificates from a test CA that the TritonDrive container trusts (`SSL_CERT_FILE`). No change to TritonDrive, and its real code path, TLS included, is what's tested | Settings for Google's endpoints (`TD_GOOGLE_*`). The server already supports them in its config, but the daemon would gain test-only settings |
| 3 | **The runner** | Go, a module of its own in `test/e2e/`, scenarios as Go tests with literal names, run inside a client container | Python and pytest |
| 4 | **Clients** | Linux clients in containers now; Windows and macOS later on VMs | — |
| 5 | **Speed checks** | Measure and compare with baselines first; fail a run only on correctness until the numbers settle | Hard speed thresholds from the start |
| 6 | **Where it runs** | Docker Compose locally first. Kubernetes later, beside the deployment work | Kubernetes from the start |

## What it can't tell

- **A simulator is not the cloud.** It behaves as the APIs are documented,
  as TritonDrive's client expects, and as a calibration run measured. Real
  providers will still surprise.
- **One gateway on both sides of S3.** cloudsim's S3 accounts and
  TritonDrive's own S3 server both run versitygw, so a quirk in it could
  show on both. The clients that test each side are independent code, and
  the calibration run against real S3 checks the simulator.
- **The numbers are relative.** Docker Desktop's kernel, and containers on
  one machine, make the figures right for comparing runs, not as absolute
  speeds of a production deployment.
- **Runs vary.** Writes of many small files wait mostly on fsync, and the
  disk under WSL 2 varies from hour to hour: the same code wrote 10,000
  files over WebDAV at 61 files a second and at 92, a quarter of an hour
  apart. A difference in time of less than half is noise until a second
  run, or the same scenario on the previous commit (a git worktree), shows
  it again. Cloud requests and bytes do not vary so: they are the figures
  to trust.
- **Clients it doesn't run:** Windows' and macOS's own clients.
