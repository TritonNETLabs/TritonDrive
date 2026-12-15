# ADR-0072: Buckets made over S3, tags and CORS

**Status:** Accepted — 2026-12-15. Amends ADR-0032: buckets can be made
and deleted over S3, objects and buckets have tags, and buckets have CORS
rules. Amended by ADR-0074: a bucket can be made with Object Lock.
Amended by ADR-0076: a bucket policy can let readers read tags.

## Context

ADR-0032 made each share a bucket, and only administrators make shares.
So a tool that makes its own bucket -- `aws s3 mb`, `rclone mkdir`,
`s3cmd mb`, many backup programs on first run -- fails, and a user has to
ask an administrator for every bucket. Tags, which backup programs use to
mark objects and lifecycle rules filter by, answer `NotImplemented`. So
do CORS rules, without which a web page can't upload to a bucket from the
browser.

versitygw already parses and checks all three. TritonDrive only has to
keep them, and decide who may make a bucket and where it goes.

## Decision

**A bucket made over S3 is a share: a new folder in a volume an
administrator picks, open to its maker alone. Its maker and the
administrators may change its tags and CORS rules, and delete it once it
is empty.**

- **Where new buckets go.** *Settings → S3 buckets* names a volume and a
  folder in it. A bucket named `logs` is the share `logs` on the folder
  `<folder>/logs`. Until an administrator picks a volume, making a bucket
  is refused, and the error says so.
- **Always a new folder.** If a folder of the bucket's name is already
  there, the bucket is refused. A bucket never opens files that were
  there before, which its maker might not be allowed to see.
- **Who may make them.** Administrators, and users an administrator lets:
  *Let make buckets over S3* on the user. Everyone else is refused with
  `AccessDenied`. versitygw passes `CreateBucket` on only for accounts
  with its *userplus* role, so every key has that role; it changes nothing
  else, and TritonDrive decides.
- **What the maker gets.** Read and write access, alone. The folder is
  theirs, made as the server so the parent folder's permissions don't
  stop it. The share is like a new share made on the *Shares* page: SMB
  clients keep no copies, there are no public links and no NFS clients.
  An administrator can change it like any share. The *Shares* page says
  who made it over S3.
- **Names.** S3's strict rules: 3 to 63 lowercase letters, digits, dots
  and hyphens, starting and ending with a letter or a digit, not shaped
  like an IP address, no `..`, not starting `xn--` or `sthree-`, not
  ending `-s3alias` or `--ol-s3`. A name any share has is refused:
  `BucketAlreadyOwnedByYou` if the caller can use that share, else
  `BucketAlreadyExists`. A region other than the node's is refused.
  Object Lock and public ACLs are refused at creation; a private ACL is
  accepted, since it changes nothing.
- **Deleting.** `DeleteBucket` works for the bucket's maker and for
  administrators, on any share they can use -- over S3, an administrator
  reaches only the shares that let them in -- and only when its folder is
  empty:
  `BucketNotEmpty` otherwise. The share goes, and so does its folder,
  unless the folder is the volume's top or another share uses it or a
  folder in it. Unfinished multipart uploads to it are cleared. The
  volume's snapshots keep what they saw.
- **Changing a bucket's settings.** Its tags and CORS rules -- and the
  settings later ADRs add -- are changed by administrators and its
  maker. Other users who may write to it can read them and get
  `AccessDenied` changing them. As with S3's ACLs, a read-only user can't
  read them.
- **Object tags.** Up to 10 an object, with S3's limits, which versitygw
  checks.
  - They are kept in the extended attribute `user.tritondrive-s3-tags`.
    Like the metadata (ADR-0032), it is set on the uploaded file before it
    is put in place, so it doesn't need the user's rights on attributes.
  - Unlike the metadata, the tags stay when the file is changed over
    another protocol: they describe the object, not its bytes. An S3 write
    replaces the object, and its tags with it.
  - `x-amz-tagging` on uploads and multipart uploads; `CopyObject` copies
    them or replaces them; `GetObjectTagging`, `PutObjectTagging`,
    `DeleteObjectTagging`; `GetObject` says how many with
    `x-amz-tagging-count`.
  - Changing them needs write access and the right to change attributes.
    The snapshots folder is read-only.
  - Reading them needs write access too. S3's ACLs have it so: a read
    grant reads the object, not its tags, and versitygw follows them.
    Bucket policies, a later piece, could open them to readers.
  - It is an ordinary extended attribute, so other protocols that show
    extended attributes show it, and snapshots keep it with the file.
- **Bucket tags.** Up to 50, kept with the share in the node's database.
- **CORS.**
  - The rules are kept with the share, as sent, up to 64 KiB.
  - versitygw checks them and answers browsers' preflight requests from
    them. It asks for them on every request that carries an `Origin`
    header, before the signature is checked, so TritonDrive answers from
    memory, whoever asks.
  - A preflight carries no signature. The bucket ACL the gateway asks for
    on it grants nothing, and the preflight is answered for any bucket
    that has rules, which tells the asker the bucket exists, as on AWS. A
    bucket without rules, or no bucket, gets the same refusal.
- **The audit log** records making and deleting a bucket, changing its
  tags or CORS rules, the new-bucket setting, and a user being allowed to
  make buckets. Each entry names who did it and from which address over
  S3. Object tags are file changes, so they are not recorded.
- **Pool imports** carry the makers, bucket tags and CORS rules, and who
  may make buckets, with the shares and users (ADR-0016).

## Consequences

- Tools that make their own bucket work against TritonDrive, once an
  administrator picks the volume and lets their user make buckets.
- A user who may make buckets can fill the chosen volume up to its quota:
  quotas are per volume, not per bucket. Pick a volume with a quota.
- Tags change nothing by themselves yet. Lifecycle rules, which are
  planned, will filter by them.
- A share made on the *Shares* page has no maker, so only administrators
  can change its settings or delete it over S3.

## Alternatives

- **A volume for each bucket.** Volumes carry a protection level and a
  quota and are an administrator's choice. One folder each in a chosen
  volume keeps that choice with the administrator.
- **Any user with an S3 key may make buckets.** One wrong script could
  fill the volume, so it is a permission an administrator gives.
- **Taking an existing folder as the bucket.** It would open files the
  maker may not be allowed to see.
- **Tags in the metadata attribute.** They would be lost each time the
  file changed over another protocol.

## Tests

- `s3.TestBuckets`: making a bucket with the AWS SDK, as a user allowed
  to and as one who isn't; strict names; a name taken, by the caller and
  by someone else; an existing folder; Object Lock, a public ACL and
  another region refused; tags given at creation; the client's address
  passed on; deleting when empty and when not, and a share the user
  didn't make; the folder going; the bucket's unfinished uploads cleared
  and another bucket's kept.
- `s3.TestObjectTags`: tags on upload, multipart upload and copy (copied
  and replaced); get, put and delete; the tag count on GET; a key too
  long; a read-only user refused; a version id refused; tags kept when
  the file changes over another protocol and gone when S3 replaces it.
- `s3.TestBucketTagsAndCORS`: bucket tags; CORS rules set, read and
  deleted; a browser's preflight answered from them, and refused without
  them and for no bucket; a presigned GET from the page given the CORS
  headers; only the maker may change them.
- `server.TestBuckets`: the setting, missing and set; the user switch;
  making as an administrator and an allowed user; deleting by the maker
  and an administrator; a folder another share uses kept; what S3 set
  kept by a change on the *Shares* page; the audit entries, with the
  client's address; the CORS cache.
- `httpapi.TestBucketRoutes`: the setting's routes, for administrators
  only; the user switch; the share's maker in the share list.
- `systemtest`: makers, bucket tags and CORS rules, and the user switch,
  stored, changed and carried by `Merge`.
- Web: the setting, the user switch and badge, the share's *Bucket made
  by* line, and the keys card telling an allowed user they can make
  buckets.
