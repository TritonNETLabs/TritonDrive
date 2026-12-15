# ADR-0073: S3 versioning

**Status:** Accepted — 2026-12-15. Amends ADR-0032: buckets can keep
earlier versions of their objects. Amended by ADR-0074: a version locked
by Object Lock can't be deleted, and a bucket with Object Lock can't
suspend its versioning. Amended by ADR-0075: lifecycle rules delete
earlier versions and delete markers.

## Context

Backup programs and `aws s3` users turn on a bucket's versioning so that
an object overwritten or deleted by mistake can be got back. TritonDrive
answered `NotImplemented`. Its snapshots keep earlier states of a whole
volume, but on a schedule and only for administrators: an object written
twice between two snapshots loses its first version.

A share is used over several protocols at once. SMB and NFS change files
in place, a few bytes at a time, and have no idea of versions: keeping a
version for every change over them would keep thousands, and none would
be a whole file the client meant to save.

## Decision

**A bucket with versioning on keeps, for each object an S3 client
overwrites or deletes, the version it replaced, in a hidden area of the
volume. Only S3's own writes and deletes keep versions.**

- **Turning it on.** `PutBucketVersioning`, by the bucket's maker or an
  administrator (ADR-0072): *Enabled* or *Suspended*. As on S3, a bucket
  whose versioning was ever on can't go back to never having had it, only
  to suspended. It is kept with the share. MFA delete isn't offered: the
  gateway doesn't pass it on.
- **What keeps a version.** With versioning on, `PutObject`, `CopyObject`
  and `CompleteMultipartUpload` keep the object they replace, and
  `DeleteObject` keeps the object it deletes and adds a delete marker.
  Each new object gets a version id, returned in `x-amz-version-id`. With
  versioning suspended, a write's object is the *null* version: it
  replaces the null version, and an object with an id is kept as before.
- **Other protocols don't.** A file changed over SMB, NFS, WebDAV, SFTP or
  the web app changes in place, and its earlier content is not kept. Its
  version id becomes *null*, as an S3 object no versioned write made. A
  file deleted, moved or renamed over them leaves its kept versions where
  they were, without a delete marker.
- **Where versions go.** A hidden area of the volume,
  `.tritondrive-versions`, like the trash (ADR-0060): no path reaches it.
  Its folders mirror the volume's, so the versions of a file belong to its
  path in the volume, and two shares of one folder see the same ones.
- **Keeping a version costs no upload.** It is a copy that shares the
  file's blocks (ADR-0062), made just before the new object is put in
  place. It keeps the file's owner, group, ACL, times, metadata and tags,
  and counts towards the volume's quota.
- **Reading versions.** `GetObject`, `HeadObject`, the object tagging
  calls, and `CopyObject`'s and `UploadPartCopy`'s source take a
  `versionId`. Reading a delete marker, or an object whose latest version
  is one, answers with `x-amz-delete-marker`, as S3 does. A version is read with the
  rights its file had: a version of a file someone couldn't read, they
  can't read either. `ListObjectVersions` lists the share's objects and
  their kept versions and delete markers, in S3's order, a page at a time.
  A key whose file is gone without a delete marker -- deleted over another
  protocol -- has no latest version.
- **Deleting versions.** `DeleteObject` with a `versionId` deletes that
  version for good. It needs write access to the share and the right to
  delete the version's file, or files in its folder, as for the trash.
  Deleting the latest version puts the one before it back in place; if
  that is a delete marker, the object stays deleted. Deleting the latest
  delete marker puts the version before it back: the object is restored.
- **Versions stay** when versioning is suspended, when the share is
  deleted on the *Shares* page, and when the file is deleted or renamed
  over another protocol. They go when deleted by version id, and, once
  lifecycle rules come, by those. `DeleteBucket` refuses a bucket with
  kept versions: `BucketNotEmpty`, as S3 has it.
- **Snapshots** keep the versions area with the volume, as they keep the
  trash; a snapshot's view doesn't serve versions.
- **The *Shares* page** says when a share keeps versions, or did. The
  audit log records versioning being turned on or suspended.

## Consequences

- Backup tools that depend on versioning, and `aws s3api
  list-object-versions` and `get-object --version-id`, work.
- Versions use space until deleted: an object overwritten daily keeps a
  version a day. Lifecycle rules, planned next but one, will expire them;
  until then a client deletes them by id.
- A versioned bucket's object changed over SMB or NFS loses its earlier
  content, as before versioning. Snapshots still cover that.
- Versions of a file renamed over another protocol stay at its old path,
  listed under its old key.
- A file or folder name of 255 bytes can't keep versions: the area adds a
  letter to each name. Writing over such an object in a versioned bucket
  fails.
- Folder objects (keys ending in `/`) hold no data and keep no versions:
  each is its null version.
- A version's place in the order comes from the clock when it is kept. A
  clock set back between two writes of one object could list them out of
  order.

## Alternatives

- **Versions for every protocol's changes.** SMB and NFS write in place in
  small pieces; versions would be partial files, thousands of them.
  Snapshots are the answer there.
- **Versions in the share's folder, hidden by name.** Every protocol would
  have to hide them, and a client that lists hidden files would see them.
- **Versions keyed by share.** A share deleted and made again would lose
  them, and two shares of one folder would disagree.
- **A copy of the data.** Sharing the blocks costs nothing to upload and
  is what copies already do.

## Tests

- `vfs.TestVersionPaths`: the area's folders mirror the volume's, a file
  and a folder of one name apart.
- `vfs.TestKeepVersion`: a kept version shares the file's blocks, keeps
  its owner, ACL, times and attributes, counts towards the quota, is read
  with the file's rights and stays when the file changes; one placed back
  replaces the file and keeps its owner and ACL; removing one takes the
  right to delete the file, and the folders it empties go; the area is
  hidden.
- `vfs.TestKeptVersionsSurviveTheFile`: versions stay when the file goes,
  and when its name becomes a folder's.
- `s3.TestVersioning`: turning it on, by whom; writes, copies and
  multipart uploads keeping what they replace, with ids, and storing no
  block; reading, heading, copying and tagging old versions; deletes
  adding delete markers, which reads answer; deleting a delete marker
  restoring the object, and the current version putting the one before
  back; a version that isn't; `DeleteObjects` with versions.
- `s3.TestVersioningSuspended`: the null version while suspended; turned
  on again; a change over another protocol making the null version; a
  suspended delete's null delete marker.
- `s3.TestListObjectVersions`: keys only versions have left, a name that
  was a file and is a folder, folder objects, prefixes, delimiters and
  pages of one and two.
- `s3.TestVersionRights`: another user refused an old version they can't
  read; `DeleteBucket` refused while versions remain, then allowed.
- `server.TestBucketVersioning`: the setting, who may change it, the audit
  entries, grants and shares carrying it, and `DeleteBucket` with a
  version kept.
- `systemtest` `BucketVersioning`: the setting stored, kept when the share
  changes and carried in grants; and by `Merge`.
- Web: the share card's versioning lines.
