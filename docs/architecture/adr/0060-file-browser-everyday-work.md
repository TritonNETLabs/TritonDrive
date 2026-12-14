# ADR-0060: The file browser's everyday work

**Status:** Accepted — 2026-12-09. A trash for what the web app deletes;
uploads that ask before replacing a file, take whole folders and resume
big files; several entries selected at once, moved, or downloaded as a
zip; searching by name; and previews. Public links, copying and
thumbnails come later. Amended by ADR-0071: upload pieces are 16 MiB, a
block each.

## Context

The web app's file browser (ADR-0051) lists, sorts, uploads files one by
one, downloads one file, makes folders, renames, deletes and restores
from snapshots. People who use it as their main way to their files miss
much of what other file browsers do:

- **Deleting is for good.** A snapshot may hold the file, if one was
  taken after it was made; otherwise it is gone.
- **An upload replaces a file of the same name without asking.** It also
  writes in place: a broken upload leaves the old file cut short.
- **A big upload starts again** when the connection drops.
- **Folders** can't be uploaded or downloaded, and nothing can be moved
  to another folder or found by name.
- **Files can't be looked at** without downloading them.

## Decision

**The volume gets a trash, a third hidden area beside S3's uploads and
the disks (ADR-0032, ADR-0056). Uploads go through the upload area and
are put in place when complete. The rest is the web app and its API.**

- **Trash.**
  - Deleting in the web app moves the entry, folder and all, to the
    volume's trash: a hidden folder at its top, `.tritondrive-trash`,
    that no path reaches over any protocol. Each item keeps where it
    was, who deleted it and when, in an attribute only the server reads.
  - Deleting needs the rights it needed before, everything below a
    folder included, and other protocols' locks bind it (ADR-0028).
  - *Restore* puts an item back where it was, making missing folders.
    If the name is taken, it is restored beside it: "report (2).pdf".
    *Delete forever* removes one; *Empty trash* removes all.
  - Items are removed 30 days after they were deleted, by an hourly
    sweep of every open volume. Until then they count towards the
    volume's quota, like snapshots' blocks.
  - Administrators see a volume's trash. Everyone else sees, in each of
    their shares, what was deleted from the share's folder, by anyone,
    and restores or removes it where they may write.
  - Only the web app's deletes go there. WebDAV, SFTP, SMB, NFS and S3
    clients delete temporary files all the time, which would fill it;
    snapshots keep what they delete.
  - A snapshot's view has no trash, and a locked private volume's waits
    until it is open.
- **Uploads put in place when complete.** A file is written in the
  upload area, then put at its path in one step (`Place`): readers see
  the old file or the new one, never half of one. If the name is taken
  the upload says so (409 `exists`), and the person picks *Replace*,
  *Keep both* or *Skip*, once or for all. A replaced file goes to the
  trash.
- **Uploads in pieces.** Files over 32 MiB go up in 8 MiB pieces: the
  upload is started, sent piece after piece, each at the offset the
  node has, then finished. After a dropped connection the browser asks
  how much the node has and goes on from there. An upload only its
  starter can see; one idle for 24 hours is removed by the trash's
  hourly sweep.
- **Folders.** A folder dragged in keeps its folders, empty ones too.
  One picked with *Upload folder* keeps its folders, but not empty ones:
  browsers leave them out of what they give the page.
- **Several at once.** Ticked entries are deleted, moved to another
  folder of the same volume or share (a rename: moving to another volume
  copies, which comes later), or downloaded.
- **Zip downloads.** A folder, or what is ticked, downloads as one zip,
  built as it goes, with no copy on the node: stored, not compressed,
  ZIP64 past 4 GiB. Links are left out. Files the person may not read
  are left out and listed in `NOT INCLUDED.txt`. It works in a
  snapshot's view too.
- **Search by name.** Words in a name, any case, in the folder shown and
  below: up to 500 results, each with its folder. Not file contents.
- **Previews.** Clicking a file shows it: images, PDFs, audio and video
  (streamed), and text up to 1 MiB, with next and previous. Previews
  are served inline only for those types, with
  `X-Content-Type-Options: nosniff`; HTML, SVG and the rest are shown
  as text or not at all, so nothing in a file runs in the web app's
  origin. No thumbnails yet.
- **The activity log** (ADR-0059) leaves file changes out, as before:
  the trash, upload, search and zip routes are quiet.

## Consequences

- Deleting in the web app frees no space for 30 days. *Empty trash* or
  *Delete forever* frees it at once.
- What the trash holds moves with the pool (it is the volume's own), so
  an imported pool keeps it.
- An interrupted upload holds its space until it finishes or is swept.
- A share's user sees what administrators deleted from the share's
  folder in its trash: they could see those files before.

## Alternatives

- **A trash for every protocol.** Office's lock files, rsync's
  temporaries and editors' swap files would fill it. Snapshots and
  Windows' *Previous Versions* already cover those clients.
- **Keeping the trash's records in the node's database.** They would not
  move with an imported pool, and could disagree with the volume.
- **tus, the resumable upload protocol.** A standard with client
  libraries, but more than this needs: four plain routes do it with the
  API's sessions and errors.
- **Compressed zips.** Most big files are compressed already; storing
  keeps downloads as fast as the disk and the network.
- **Thumbnails now.** They need decoding images on the node, a cache, and
  formats the standard library lacks (HEIC). Later.
