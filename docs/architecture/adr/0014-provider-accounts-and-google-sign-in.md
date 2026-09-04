# ADR-0014: Real provider drivers, and how accounts are added

**Status:** Accepted — 2026-11-26. Amended by ADR-0038: an account that
reports no size, S3 among them, is added with the most the pool may store
in it.

## Context

A pool needs real accounts: Google Drive, S3-compatible buckets, and local or
mounted disks. Adding one from the web application must find out whether it
works and how much space it has, without touching anything it does not own.

## Decision

- Three drivers, each a `backend.Backend` registered by name (ADR-0006) and
  passing `backendtest.Run`:
  - `gdrive` keeps objects in the account's hidden **application data
    folder** with the `drive.appdata` scope, so TritonDrive cannot see or
    change the person's own files and they cannot see its objects. It uses
    simple uploads below 5 MiB and resumable uploads above, honours
    `Retry-After`, removes duplicate names Drive allows, and reports the
    account's storage quota.
  - `s3` uses minio-go for AWS, R2, B2, Wasabi and MinIO. Buckets report no
    capacity; an operator quota bounds them, and is required (ADR-0038).
  - `folder` stores objects as files under a directory and reports the
    filesystem's size and free space.
- **Google sign-in uses the operator's own OAuth client** (a "web
  application" client created in their Google Cloud project, stored sealed).
  The redirect URI is `<TD_PUBLIC_URL>/api/oauth/google/callback`; the state
  parameter is single-use, expires after 15 minutes and is bound to the
  administrator who started it. Each account's failure domain is
  `google/<email>`, so the same account cannot be registered twice.
- **Registering an account is read-only.** The probe lists `td/` (proving the
  credentials and finding existing pools to import) and asks for usage. It
  writes nothing; a pool writes its superblock when it is created.

## Consequences

- An S3 key that can list but not write passes registration and fails at
  pool creation, with the provider's message.
- Google's verification process applies to OAuth clients used by people
  outside the operator's organisation; for a personal NAS the client stays
  in "testing" with the owner as a test user.
