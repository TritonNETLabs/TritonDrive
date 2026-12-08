# 2026-12-09 — Public links, copies and thumbnails

The file browser's second part. People can share a file or a folder by
link with anyone who has no account. Copies in a volume take no time and
no space, through the web app, WebDAV and S3; administrators can copy
into another volume in the background. Pictures show thumbnails, in the
list and in a grid. ADR-0061 and ADR-0062 record the design.

## What was built

- **Copies in a volume** (`vfs/copies.go`, `meta` in every driver):
  `Volume.Copy` makes new inodes over the same blocks in one
  transaction, like a restore. A taken name gets a number; a folder
  can't go into itself; quotas and rights hold. WebDAV `COPY` and S3
  `CopyObject` use it.
- **Copies to another volume** (`server/copies.go`): read and written
  again in the background, with progress, *Cancel*, and records of how
  the last ones ended.
- **Thumbnails** (`vfs/thumbs.go`): JPEGs up to 256 pixels a side, EXIF
  orientation applied, made two at a time when first shown and kept in
  a fourth hidden area of the volume, swept hourly.
- **Public links** (`server/publiclinks.go`, migration 17): off until an
  administrator turns them on, then only in shares that allow them. A
  link reads as its maker, with their rights now, and follows the
  inode. Optional password, expiry, a sealed code so its maker sees the
  address again, downloads counted. Anyone opens one under `/api/l/`
  and `/l/{code}`, read-only.
- **The web app**: *Copy to…* (and a panel for copies to another
  volume), thumbnails, a *Grid* view, *Share link…*, the link's page
  for visitors, *Sharing → Public links*, a user's own links on
  *My shares*, the Settings switch and the share's box.
- **Tests.** Unit and API tests for all of it; web tests; on the bench
  `TestSmokePublicLinks`, `TestSmokeCopiesShareBlocks`,
  `TestSmokeCopyToVolume` and `TestSmokeThumbnails`.

## What was found

- **Copies send nothing to the clouds.** On the bench, four copies of a
  24 MiB file and a folder -- 100 MiB of copies, by the web app, WebDAV
  and S3 -- took 0.00 MiB of uploads.
- **A finished copy could read as stopped.** Listing copies read their
  records before taking the lock a copy holds while it saves how it
  ended, so a listing at that moment saw a running record with no copy
  behind it: "stopped", as after a restart. The web app stops asking
  once nothing runs, so it would have kept showing it. The listing now
  reads under the lock; a test follows twenty copies as they end.
- **Key rotation and links.** Rotation re-seals link codes; a test now
  checks a link's address is the same after a rotation and a restart,
  and still opens.
- **The copy job's JSON** was camelCase (`totalFiles`), unlike the rest
  of the API. It is snake_case now.
- **Web uploads kept their upload's note.** A file put in place by
  `FinishUpload` kept the hidden `user.tritondrive.note` that said what
  the upload was for. No one saw it, but it stayed on every file the web
  app uploaded. `Place` now drops it, as `Untrash` drops the trash's
  note. Files uploaded before keep theirs; nothing reads it there.
- **On a phone** a link's buttons ran past its card, the administrators'
  list hid who made each link, and finished copies had no way to close
  their panel. All three are fixed.
