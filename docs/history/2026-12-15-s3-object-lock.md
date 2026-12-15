# 2026-12-15: S3 Object Lock

ADR-0074. The third piece of the protocol gaps: S3 tools can lock what
they write, and TritonDrive keeps a locked file unchanged over every
protocol.

## Why

Backup programs lock their backups with S3 Object Lock, so ransomware or a
mistake can't delete them before their time. TritonDrive refused buckets
with Object Lock, so those programs refused TritonDrive, or wrote without
the protection their users chose.

## What changed

- **Turning it on.** `CreateBucket` with Object Lock turns versioning on
  with it. `PutObjectLockConfiguration`, by the maker or an
  administrator, turns it on for a bucket that keeps versions, and sets
  a default retention. It can't be turned off, and versioning can't then
  be suspended. Kept with the share (migration 20) and carried in its
  grants.
- **Locks.** A retention (governance or compliance, until a date) and a
  legal hold, set by a write's headers, the bucket's default, or
  `PutObjectRetention` and `PutObjectLegalHold` later. They are a reserved
  extended attribute of the file, which no protocol sees. Kept versions
  keep theirs; copies and restores as copies drop them.
- **Every protocol.** The volume refuses to change a locked file's data,
  times or name, to delete it, trash it or place over it, and to restore a
  snapshot over it, its folder or the volume. Permissions, ACLs and
  attributes still change. An S3 overwrite or delete of a locked key
  works: the file is kept as a version first, and only then replaced.
- **Open handles.** Writes logged before a lock are merged when it is
  set; a handle writing after it is refused, and anything it logged is
  dropped.
- **Administrators** lift a bucket's governance retentions on the
  *Shares* page. S3's bypass header isn't honoured: versitygw keeps it for
  its own admin role. Compliance retentions keep their share from being
  deleted or moved, and their volume from being deleted, with the date in
  the message.
- **Web app.** The share card says what Object Lock does to new files. The
  file browser says why a locked file can't change. The audit log records
  Object Lock turned on, default retentions and governance lifted.

## Found on the way

- **Full blocks commit as they fill.** A large write to a file locked
  while it was open fails at the write, not at the close. The test takes
  either.
- **A locked private volume could never be deleted** if checking for
  compliance retentions read its files the usual way, which a locked
  volume refuses. The check reads the namespace directly: names and
  attributes aren't sealed (ADR-0045).
- **versitygw's error checks are exact.** It compares the "no Object Lock
  configuration" error by value, so the backend returns that exact error.
- **Admin actions must leave an audit entry.** Lifting governance where
  none was locked now says it changed nothing.
- **A planned smoke test** listed versioning, tagging and Object Lock as
  unsupported. The coverage list no longer does.

## Tests

`vfs.TestRetentionKeepsAFile`, `vfs.TestRetentionRules`,
`vfs.TestRetentionStopsOpenHandles`, `vfs.TestRetainedVersions`,
`vfs.TestEndGovernance`, `s3.TestObjectLock`, `s3.TestObjectLockDefaults`,
`server.TestBucketObjectLock`, `httpapi.TestBucketRoutes`,
`httpapi.TestRetainedFiles`, `systemtest` (BucketObjectLock and the
merge), and the web test in `s3.test.tsx`.
