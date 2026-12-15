# 2026-12-15: S3 bucket policies

ADR-0076. The fifth piece of the protocol gaps, and the last of the S3
ones: buckets can have policies, and a bucket can be public.

## Why

S3 tools set bucket policies to narrow what a bucket allows, and web
sites to let anyone read a bucket. TritonDrive answered `NotImplemented`,
so tools that set one in their setup failed.

## What changed

- **The calls.** `PutBucketPolicy`, `GetBucketPolicy`,
  `DeleteBucketPolicy` and `GetBucketPolicyStatus`, by the bucket's maker
  or an administrator. Kept with the share, with who set it (migration
  22). versitygw checks the document and applies it to every request.
- **Users in policies.** Each key's account carries its user's ARN,
  `arn:aws:iam::tritondrive:user/<name>`, and the key service tells
  versitygw which principals name users. Access keys and unknown users
  are refused.
- **Only taking away.** Grants still decide what is served. A deny wins;
  an allow can lift what S3's ACLs keep from readers, such as reading
  tags, but gives nobody a share or a write.
- **Public buckets.** A switch in *Settings → S3 buckets*, off at first.
  While on, a policy may let everyone (`"*"`) read, only with `s3:Get`
  and `s3:List` actions. Unsigned requests versitygw lets through read as
  whoever set the policy, read-only. Off, they're refused, and the
  policies stay.
- **Web app.** The share card says when a bucket has a policy and when
  it's public. The audit log records the switch and policy changes.

## Found on the way

- **versitygw matches a policy's principals to access keys** unless an
  account has an ARN, and TritonDrive's key service said no principal
  existed, so every named one was refused. Giving accounts ARNs and
  resolving principals to users fixes both, and names people, not keys.
- **A bucket's owner can always change its policy** in versitygw, as on
  S3. Every writable caller is the owner in TritonDrive's ACLs, so the
  server still lets only the maker and administrators change it.
- **The policy arrives in a reused buffer**, like CORS rules (ADR-0072):
  it is copied before it is kept.

## Tests

`s3.TestBucketPolicy`, `s3.TestPublicBucket`, `server.TestBucketPolicy`,
`httpapi.TestBucketRoutes`, `systemtest` (BucketPolicy and the merge),
and the web tests in `s3.test.tsx`.
