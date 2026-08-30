# 2026-11-29 — What the speed bench found, fixed

The first full speed run (`2026-11-29-e2e-speed.md`) found five things in
TritonDrive. Four ADRs fix them; the run after the fixes,
`20261129-093537-speed`, is the bench's baseline now.

- **SMB names in another case** (ADR-0033): Samba asks the FUSE mount for
  a name typed in another case instead of reading the folder. Creating
  10,000 files over the Linux SMB client went from 1.4 a second, falling,
  to 21.
- **Reading only what is read** (ADR-0034): a first read fetches the range
  asked for, not the whole block, unless the block is in a pack; parallel
  misses of one pack share one read. Concurrent cold reads of small files
  download what they read, where the AWS CLI had downloaded six times as
  much; a thumbnail costs its frame.
- **Storing each block once** (ADR-0035): a commit stores only complete
  blocks while a file is being written, a sync's half-written block waits
  on local disk, and S3 parts are written in place. 1 GiB written uploads
  1.5 GiB from sequential and S3 clients (3.0 GiB and 1 GiB downloaded for
  the AWS CLI before), 1.7 to 2.3 GiB from NFS.
- **SMB caching off for new shares** (ADR-0036): another protocol's change
  waits, up to 100 ms, for the mount to drop what the kernel cached of the
  file -- only a file the kernel may hold pages of.

## The bench

- Cloud deletes are counted apart from other requests: a purge of released
  blocks an hour after a large rewrite had looked like one scenario's
  43,671 requests.
- `E2E_DEBUG_LISTEN=:6060` turns on TritonDrive's pprof for profiling a
  scenario.
- Runs vary: small-file writes wait mostly on fsync, and the disk under
  WSL 2 varies from hour to hour. The same code wrote 10,000 files over
  WebDAV at 61 and at 92 files a second a quarter of an hour apart; a
  slowdown first blamed on the narrower drop wait was this, shown by
  running the commit before it in a git worktree. Cloud requests and bytes
  do not vary so: they are the figures to trust.

Still open: listing 10,000 files over SMB takes 27 s, against 1.9 s over
NFS 4.
