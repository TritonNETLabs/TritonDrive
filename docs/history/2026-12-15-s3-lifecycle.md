# 2026-12-15: S3 lifecycle rules

ADR-0075. The fourth piece of the protocol gaps: S3 tools can set
lifecycle rules, and TritonDrive applies them once a day.

## Why

Backup and log tools set lifecycle rules so old data goes on its own.
TritonDrive answered `NotImplemented`, so those tools failed to set up,
or set up without their clean-up and filled the volume. With versioning,
every overwrite kept a version that only a client could delete.

## What changed

- **The calls.** `PutBucketLifecycleConfiguration`,
  `GetBucketLifecycleConfiguration` and `DeleteBucketLifecycle`, by the
  bucket's maker or an administrator; anyone who can use the bucket reads
  them. versitygw routes the three to `NotImplemented` after its checks;
  a middleware on the gateway answers in its place. Kept with the share
  (migration 21).
- **Rules.** Expiration (days, a date, or lone delete markers),
  noncurrent version expiration (days, keeping the newest few), and
  clearing unfinished multipart uploads. Filters by prefix, tag and size,
  alone or together. Checked as S3 checks them. Transitions are refused:
  there is nowhere to move data to.
- **The daily run.** At start and every 24 hours, on the gateway's own
  backend, with the same locks as requests. It acts for the bucket, as
  the System actor, whoever owns each file. Expired objects are deleted
  as an S3 delete would: with a delete marker when versioning is on.
  Object Lock keeps what it locks; those are tried again the next day.
- **Days** count to the first midnight UTC after they are up, as S3's.
  An object's count from its last write, or its file's last change if
  later: a file copied in over SMB with an old date waits its days.
- **Web app.** The share card says how many rules clear out a bucket's
  old files. The audit log records rules set, changed or removed, and each
  run that deleted something, with how much.
- `go.mod` requires fiber directly: the middleware uses it.

## Found on the way

- **Old file dates.** Counting from an object's modification time alone
  would delete a file copied in with its original date on the first run.
  Days count from the later of its modification and change times.
- **Deleting by version id over S3** puts the version before the latest
  delete marker back in place (ADR-0073). Rules delete versions and
  markers straight from the versions area instead: what they delete is
  only ever gone, nothing comes back.

## Tests

`s3.TestLifecycleRules`, `s3.TestLifecycleExpires`,
`s3.TestLifecycleVersions`, `server.TestBucketLifecycle`, `systemtest`
(BucketLifecycle and the merge), and the web test in `s3.test.tsx`.
