# 2026-12-15: S3 versioning

ADR-0073. The second piece of the protocol gaps: a bucket can keep the
earlier versions of what S3 tools write over or delete.

## Why

Backup programs and `aws s3` users turn on versioning so that an object
overwritten or deleted by mistake can be got back. TritonDrive answered
`NotImplemented`. Snapshots keep earlier states, but on a schedule and for
administrators only.

## What changed

- **Turning it on.** `PutBucketVersioning`, by the bucket's maker or an
  administrator: on, or suspended. Kept with the share and carried in its
  grants, so writes don't ask the store.
- **What is kept.** With it on, a write (`PutObject`, `CopyObject`, a
  multipart upload) keeps the object it replaces, and a delete keeps the
  object and adds a delete marker. Every new object gets a version id.
  Suspended, a write is the null version and replaces the null one.
- **Only S3's changes.** A file changed over another protocol changes in
  place and becomes the null version; deleted or renamed, its versions
  stay at its old path.
- **Where.** A hidden area of the volume, `.tritondrive-versions`, beside
  the trash. Its folders mirror the volume's, a letter before each name,
  so a name that was a file and is a folder keeps both. A version is a
  copy sharing the file's blocks: nothing is uploaded. It keeps the file's
  owner, ACL, times, metadata and tags, and counts towards the quota.
- **Reading.** `GetObject`, `HeadObject`, the tagging calls and copy
  sources take a version id; a version is read with its file's rights.
  `ListObjectVersions` walks the share and the area together, so keys
  that only versions have left are listed, a page at a time.
- **Deleting.** A version id deletes that version for good. Deleting the
  current version, or the latest delete marker, puts the version before
  it back, with its own owner and ACL. `DeleteBucket` refuses a bucket
  with versions kept.
- **The web app** says on the *Shares* page which shares keep versions,
  or did. The audit log records versioning turned on or suspended.
- **Store.** Migration 19: a share's versioning, carried by pool imports.

## Found on the way

- **MFA delete can't be refused.** versitygw reads the versioning request
  itself and passes the backend only the status. The ADR says MFA delete
  isn't offered rather than that it is refused.
- **Putting a version back made it the caller's.** `Place` gives a file
  the owner and ACL of a new one made there, right for uploads. A version
  put back would have lost its owner's rights. Versions keep theirs.
- **versitygw asks for versioning before writes.** Its Object Lock check
  calls `GetBucketVersioning` on overwrites. It is answered from the
  grant, not the system store.

## Tests

`vfs.TestVersionPaths`, `vfs.TestKeepVersion`,
`vfs.TestKeptVersionsSurviveTheFile`, `s3.TestVersioning`,
`s3.TestVersioningSuspended`, `s3.TestListObjectVersions`,
`s3.TestVersionRights`, `server.TestBucketVersioning`, `systemtest`
(BucketVersioning and the merge), and the web test in `s3.test.tsx`.
