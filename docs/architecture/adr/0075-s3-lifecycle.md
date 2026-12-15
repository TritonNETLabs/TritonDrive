# ADR-0075: S3 lifecycle rules

**Status:** Accepted — 2026-12-15. Amends ADR-0032: buckets can have
lifecycle rules. Amends ADR-0073: lifecycle rules delete earlier versions
and delete markers.

## Context

Backup and log tools set lifecycle rules on their buckets so old data
goes on its own: logs after 30 days, earlier versions after a week,
uploads that never finished after a day. TritonDrive answered
`NotImplemented`, so those tools failed to set up, or set up without
their clean-up and filled the volume. With versioning (ADR-0073), every
overwrite keeps a version; without rules, only a client deleting them by
id frees the space.

versitygw (ADR-0032) has no lifecycle support of its own: it routes the
three calls to a `NotImplemented` answer, after its usual checks.

## Decision

**A bucket's maker or an administrator sets lifecycle rules over S3.
Once a day, TritonDrive applies them: it deletes the objects, earlier
versions, delete markers and unfinished uploads they say to.**

- **The calls.** `PutBucketLifecycleConfiguration`,
  `GetBucketLifecycleConfiguration` and `DeleteBucketLifecycle`. The
  gateway checks each request's signature and bucket as for any call;
  TritonDrive then answers in place of its `NotImplemented`. Anyone who
  can use the bucket reads its rules; its maker and administrators change
  them (ADR-0072). The rules are kept with the share.
- **What a rule can do.**
  - *Expiration*: delete objects a number of days after they were
    written, or from a date on. Or, instead, delete a delete marker that
    is all a key has left (`ExpiredObjectDeleteMarker`).
  - *NoncurrentVersionExpiration*: delete earlier versions a number of
    days after they were replaced, keeping the newest few if asked
    (`NewerNoncurrentVersions`, up to 100).
  - *AbortIncompleteMultipartUpload*: clear multipart uploads a number
    of days after they began.
- **What a rule applies to.** A prefix, a tag, a size range, or several
  of these together, as S3 has them. The older rule-level prefix is
  taken and answered as a filter. A rule is *Enabled* or *Disabled*.
- **What is refused.** Transitions, and noncurrent version transitions:
  TritonDrive keeps every object in one place, so there is nowhere to
  move them; such rules are refused with `InvalidRequest`, rather than
  stored and ignored. As on S3, a rule that clears uploads or delete
  markers can't filter by tag or size, a date must be midnight UTC, and
  a rule has exactly one way to expire. Up to 1,000 rules, with unique
  IDs; a rule without one gets one.
- **When they run.** When the node starts, then every 24 hours. Days
  count as S3 counts them: to the first midnight UTC after the time is
  up. An object's days count from when it was last written, or its file
  last changed in any way: a file copied in over SMB with an old date
  waits its days from when it came.
- **Who acts.** The rules act for the bucket, as S3's do, whoever owns
  each file and whatever its permissions. Object Lock (ADR-0074) still
  holds: a locked version is skipped, and tried again the next day.
- **What deleting does.** In a bucket keeping versions, an expired object
  gets a delete marker and its data becomes an earlier version, as a
  delete over S3 does; a rule for earlier versions deletes it later.
  Without versioning, the file is deleted. As with any delete over S3,
  nothing goes to the trash.
- **The *Shares* page** says when a bucket has lifecycle rules, and how
  many. The audit log records the rules set, changed or removed, and
  each daily run that deleted something, with how much.

## Consequences

- Tools that set lifecycle rules work, and versioned buckets don't grow
  without end.
- A rule deletes data on its own, every day, across every protocol's view
  of the share: a share used over SMB, given an S3 rule for `""` with 30
  days, loses every file not changed in 30 days. Rules are set over S3
  only, by those who manage the bucket, and the share card shows them.
- Rules that move data to cheaper storage are refused. Tools that set
  them along with expiry must leave them out.
- A large bucket is walked once a day; on a slow volume the run takes a
  while. It takes the same locks as S3 requests.

## Alternatives

- **Storing transitions and ignoring them.** Tools would believe data
  moved that didn't; refusing says so plainly.
- **Running rules on every request.** S3 doesn't; a daily run is what
  tools expect, and keeps requests quick.
- **Acting as the bucket's maker.** Files written over other protocols,
  by others, would stay; S3's rules act for the bucket.
- **Rules on the *Shares* page.** Tools set them over S3; a form in the
  web app could come later.

## Tests

- `s3.TestLifecycleRules`: setting, reading and removing rules, by whom;
  IDs given; the rule-level prefix answered as a filter; transitions and
  every invalid rule refused, leaving the rules as they were.
- `s3.TestLifecycleExpires`: objects expired by prefix, tag and size, in
  folders; disabled rules and rules not yet due do nothing; a file
  copied in with an old date waits; unfinished uploads cleared; the run's
  report.
- `s3.TestLifecycleVersions`: earlier versions deleted, the newest kept;
  a lone delete marker deleted; a locked version kept; an expired object
  kept as a version under a delete marker.
- `server.TestBucketLifecycle`: rules set, by whom, and their audit
  entries; the share list's count; the rules handed to the gateway with a
  grant for the bucket; the run's audit entry.
- `systemtest` `BucketLifecycle`: the rules stored and carried, and by
  `Merge`.
- Web: the share card's lifecycle line.
