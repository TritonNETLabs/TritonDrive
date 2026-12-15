# ADR-0074: S3 Object Lock

**Status:** Accepted — 2026-12-15. Amends ADR-0032 and ADR-0072: buckets
can be made with Object Lock. Amends ADR-0073: a locked version can't be
deleted, and a bucket with Object Lock can't suspend its versioning.

## Context

Backup programs (Veeam and many NAS backup tools) lock what they write
with S3 Object Lock, so that ransomware, or a
mistake, can't delete or change a backup before its time. TritonDrive
answered `NotImplemented` at bucket creation, and those programs either
refused the bucket or wrote without the protection their users chose.

S3 locks a *version* of an object: its data can't change and the version
can't be deleted until the lock ends. A share is used over several
protocols at once, so a lock S3 alone kept would mean nothing: the same
file could be deleted over SMB.

versitygw (ADR-0032) keeps the S3 side: it parses the calls and headers,
asks the backend for the bucket's configuration and an object's
retention and legal hold, and refuses what they forbid. Its governance
bypass is for its own admin role or a bucket policy; TritonDrive's keys
are ordinary users.

## Decision

**A bucket made with Object Lock, or given it later, lets S3 tools lock
object versions for a time (retention) or until released (legal hold).
TritonDrive keeps a locked file unchanged over every protocol.**

- **Turning it on.** `CreateBucket` with Object Lock, which also turns
  versioning on; or `PutObjectLockConfiguration` on a bucket whose
  versioning is on, by its maker or an administrator (ADR-0072). It is
  kept with the share. Once on, it stays on, and the bucket's versioning
  can't be suspended. The configuration can give a *default retention*:
  a mode and a number of days or years for every new object that doesn't
  ask for its own.
- **Locking an object.** `PutObject`, `CopyObject` and
  `CreateMultipartUpload` take a mode, a date and a legal hold; without
  them, a new object gets the bucket's default retention. A copy is
  locked as it asks, or as its bucket's default, never as its source.
  `PutObjectRetention` and `PutObjectLegalHold` change a version's lock
  later; they need the right to write the file's data. Folder objects
  (keys ending in `/`) hold no data and can't be locked.
- **Modes.**
  - *Governance*: a retention can be lengthened over S3, not shortened or
    ended. S3's bypass header isn't honoured. An administrator lifts a
    bucket's governance retentions on the *Shares* page, all at once.
  - *Compliance*: a retention can only be lengthened. Nobody, not even an
    administrator, can shorten or end it.
  - *Legal hold*: on or off, by anyone who may write the file, whatever
    its retention.
- **What a lock keeps, over S3.** The locked version can't be deleted by
  its id. Writing over its key or deleting the key works as on S3: the
  version is kept, and a new version or a delete marker is added.
- **What a lock keeps, over every other protocol.** SMB, NFS, WebDAV,
  SFTP and the web app can read a locked file but not write it, shorten
  it, change its times, rename or move it, delete it or move it to the
  trash. A snapshot can't be restored over it, its folder or its volume.
  Its permissions, ACL and extended attributes can still change: they
  aren't its data. Another hard link to it is the same file and can't be
  deleted either. A folder holding locked files can be renamed or moved,
  but not deleted.
- **Open files.** Writes made before a lock are saved first, so the lock
  keeps the file as they left it. A handle open since can write no more:
  its writes fail.
- **Where the lock is kept.** In a reserved extended attribute of the
  file, which no protocol can see or set. Kept versions (ADR-0073) keep
  their lock. A copy, and a snapshot restored as a copy, are new files:
  they aren't locked.
- **Shares and volumes.** A bucket holding files or versions locked in
  compliance mode can't be deleted on the *Shares* page or moved to
  another folder, and a volume holding any can't be deleted, until the
  last retention ends. The message gives the date. Governance and legal
  holds don't stop these: an administrator can lift both.
- **The *Shares* page** says which buckets have Object Lock, and their
  default retention. The audit log records Object Lock turned on, a
  default retention changed, and governance locks lifted.

## Consequences

- Backup programs that need Object Lock accept TritonDrive's buckets,
  and what they lock stays locked over every protocol.
- A compliance retention can't be undone. A bucket given one by mistake
  keeps its files, and the space they use, until it ends. Its volume
  can't be deleted until then.
- Locks hold against TritonDrive's users and administrators, not against
  someone with the storage accounts' keys or the node's disk: they could
  delete the blocks or the metadata. Locks time out by the node's clock;
  a clock set ahead ends them early.
- A versioned file changed over SMB or NFS is changed in place
  (ADR-0073). A locked one can't be: programs that save by writing in
  place fail on it, as they should.
- An unfinished upload is not locked until it completes.

## Alternatives

- **Locks over S3 only.** The same file could be deleted over SMB: no
  protection at all.
- **The governance bypass over S3.** versitygw grants it only to its admin
  role or through bucket policies, which TritonDrive doesn't have yet.
  Making every key an S3 admin would give them every bucket. The web app
  is where administrators already act.
- **Locking the folder.** S3 locks versions, not prefixes, and a folder
  locked whole would stop new files too.
- **Keeping the lock in the share's settings.** Lost with the share, and
  not seen by other shares of the same folder. The file carries it.

## Tests

- `vfs.TestRetentionKeepsAFile`: writes, truncation, times, deletes (also
  by the system), trash, renames, restores over the file, its folder or
  its volume, placing over it: all refused; reading, permissions, ACLs,
  attributes, links and moving the folder allowed; copies and restores as
  copies not locked; all allowed once the retention ends.
- `vfs.TestRetentionRules`: who may lock; files only; governance and
  compliance rules; legal holds.
- `vfs.TestRetentionStopsOpenHandles`: writes logged before the lock kept;
  writes after it refused.
- `vfs.TestRetainedVersions`: kept versions keep the lock; replacing a
  locked file kept as a version; `RetainedUntil`.
- `vfs.TestEndGovernance`: governance ended in a folder and its versions,
  legal holds and compliance kept.
- `s3.TestObjectLock`: a bucket made with Object Lock; retention and legal
  hold on writes, multipart uploads and later; a locked version not
  deleted; overwrites and deletes adding versions and markers; refused
  over other protocols; copies not locked; refused where Object Lock is
  off, and on folders.
- `s3.TestObjectLockDefaults`: Object Lock turned on later, by whom, only
  with versioning; the default retention; governance not shortened, even
  with the bypass header; `DeleteObjects` refusing a locked version;
  versioning not suspended.
- `server.TestBucketObjectLock`: making and turning on, the audit
  entries, grants and shares; lifting governance; a bucket and a volume
  kept by compliance.
- `systemtest` `BucketObjectLock`: the setting stored and carried, and by
  `Merge`.
- `httpapi.TestBucketRoutes`, `httpapi.TestRetainedFiles`: the lift route,
  for administrators only; the file browser's refusals and their message.
- Web: the share card's Object Lock line and lifting governance locks.
