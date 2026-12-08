# ADR-0062: Copies and thumbnails

**Status:** Accepted — 2026-12-09. Copies in a volume that share its
blocks, over the web app, WebDAV and S3; copies to another volume as a
background job; thumbnails of pictures, kept in the volume.

## Context

The file browser moves entries (ADR-0060) but can't copy them. WebDAV's
`COPY` and S3's `CopyObject` read every byte and write it again: a copy
of a 10 GiB folder uploads 10 GiB to the clouds, though the blocks are
already there. Snapshot restores (ADR-0021) already make new files over
the same blocks. And folders of photos show only icons.

## Decision

**A copy in a volume makes new inodes over the same blocks, as a restore
does. A copy to another volume writes the data again, in the
background. Thumbnails are made on demand and kept in a hidden area of
the volume.**

- **Copies in a volume.** `Volume.Copy` copies an entry, everything below
  it included, into a folder, in one transaction: new inodes whose files
  reference the same blocks, so nothing is re-encrypted or uploaded.
  - Writes still in the write log (ADR-0054) go into blocks first, as for
    a snapshot.
  - It needs the right to read every entry copied and to add to the
    folder. Copies belong to whoever copies, with the permissions the
    folder passes down, as a copy made over WebDAV or SMB would; modes,
    times, links and extended attributes are kept.
  - A copy never replaces anything. A taken name gets a number:
    "report (2).pdf". A folder can't be copied into itself.
  - Copies count towards the volume's size limit, once each.
  - From a snapshot's view, administrators copy entries into the live
    volume: a restore to a folder of their choice.
- **WebDAV `COPY` and S3 `CopyObject`** use the same copy: instant, with
  no upload, whatever the size.
- **Copies to another volume** are for administrators. They read the
  files and write them again into the other volume, under its keys, in
  the background: the page shows how far it got, and *Cancel* stops it.
  What was copied stays. A restart stops a copy, which says so; it isn't
  started again.
- **Thumbnails.** Pictures -- JPEG, PNG, GIF, WebP and BMP, up to 50 MiB
  -- get a thumbnail, at most 256 pixels a side, as JPEG. A JPEG is
  turned the way its camera saved it.
  - They are made when someone looks at the folder, two at a time per
    node, and kept in the volume's hidden `.tritondrive-thumbnails` area,
    named after the file's inode and its content, so a changed file gets
    a new one. Encrypted like everything else, they move with the pool
    and stay locked with a private volume.
  - They count towards the volume's size: about 15 KB a picture.
  - The hourly sweep (ADR-0060) removes thumbnails of files that changed
    or are gone.
  - Thumbnails are served as JPEG, decoded and encoded on the node, so
    nothing a file holds reaches the browser but pixels.
- **The file browser** gets *Copy to…*, thumbnails in the list, and a
  *Grid* view with big ones.

## Consequences

- A copy in a volume costs no upload and no time, but frees no space
  when the original is deleted: both reference the blocks until both
  are gone.
- A thumbnail area holds small files that go to the clouds packed with
  other small blocks (ADR-0022).
- HEIC and AVIF photos, videos and PDFs get no thumbnail: there is no
  pure-Go decoder for the first two, and the rest need ffmpeg or a PDF
  renderer in the image.

## Alternatives

- **Copying bytes everywhere.** Simple, but slow and costly for big
  copies, and it is what WebDAV and S3 clients already get.
- **Copies to another volume sharing blocks.** Blocks are encrypted
  under the volume's file keys, and a private volume has a key of its
  own: the keys would have to be wrapped again for the other volume, and
  a block could belong to two volumes' quotas. Writing the data again
  keeps volumes apart.
- **Thumbnails in the node's local cache.** Not counted and not uploaded,
  but lost with the node, and they would need encryption of their own
  for private volumes. The volume's own area needs no new key.
- **Thumbnails made at upload.** Files arrive over every protocol; making
  them when a folder is looked at covers all of them.
