# 2026-12-15: S3 buckets, tags and CORS

ADR-0072. The first piece of the protocol gaps: S3 tools can make and
delete their own buckets, and objects and buckets have tags and CORS
rules.

## Why

Every share was a bucket, and only administrators made shares. `aws s3 mb`,
`rclone mkdir` and backup programs that make their own bucket on first run
failed. Tags and CORS rules answered `NotImplemented`, so tools that mark
objects with tags, and web pages uploading from the browser, didn't work.

## What changed

- **Where buckets go.** *Settings → S3 buckets* picks a volume and a
  folder. Until one is picked, no bucket can be made, and the error says
  so.
- **Who may make them.** Administrators, and users given *Let make buckets
  over S3* on the *Shares* page. Keys now carry versitygw's *userplus*
  role, which is what lets `CreateBucket` reach TritonDrive.
- **A new bucket** is a share on a new folder, read and write for its
  maker alone, with S3's strict names. A taken name, or a folder already
  there, is refused. Its maker or an administrator deletes it once empty;
  the folder goes unless another share uses it, and its unfinished
  multipart uploads are cleared.
- **Tags.** Object tags in their own extended attribute, set with the
  upload and kept when the file changes over another protocol; on
  uploads, multipart uploads and copies; read, replaced and deleted on
  their own; counted on GET. Bucket tags with the share.
- **CORS.** Rules kept with the share and served from memory; browsers'
  preflights answered from them.
- **The audit log** records buckets made and deleted, their tags and CORS
  rules, the new-bucket place and the user switch, with the S3 client's
  address.
- **Store.** Migration 18: a share's maker, tags and CORS rules, and a
  user's bucket switch, carried by pool imports.

## Found on the way

- **CORS rules came in a reused buffer.** versitygw passes `PutBucketCors`
  the request body, which fasthttp reuses for the next request. Kept as
  it was, the rules were overwritten by the next upload's bytes. The
  backend now copies them.
- **Preflights reached the bucket ACL unsigned.** versitygw asks the
  backend for the bucket ACL on every preflight, which carries no
  signature, and the backend refused callers without a key. An unsigned
  OPTIONS request now gets an ACL that grants nothing.
- **Read-only users can't read tags.** versitygw follows S3's ACLs, where a
  read grant reads objects but not their tags. Kept, and written in the
  ADR; bucket policies could open them later.
- **A save test checked too soon.** `vfs.TestSharedHandleSaves` failed
  once in the full run: it counted the saves begun 50 ms after starting
  them in the background, and under load the second hadn't begun. It and
  two tests like it now wait until the saves have begun. Under the whole
  suite's load they passed 100 times in a row.

## Tests

`s3.TestBuckets`, `s3.TestObjectTags`, `s3.TestBucketTagsAndCORS`,
`server.TestBuckets`, `httpapi.TestBucketRoutes`, `systemtest` (Buckets and
the merge), and the web tests in `s3.test.tsx`.
