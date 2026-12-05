# 2026-12-09 — The file browser's everyday work

The web app's file browser now keeps what it deletes in a trash, asks
before replacing a file, uploads whole folders, and goes on with big
uploads after a dropped connection. Several entries can be deleted, moved
or downloaded as one zip at once. It searches by name and previews files.
ADR-0060 records the design. Public links, copying and thumbnails come
later.

## What was built

- **The trash** (`vfs/trash.go`): a third hidden area of the volume,
  beside S3's uploads and the disks. `Trash` moves an entry there under
  an id, with a note of where it was, who deleted it and when, after the
  same checks a delete makes: rights, everything below a folder, other
  protocols' locks. `Untrash` puts it back, making folders, or beside a
  taken name as "report (2).pdf". `DeleteTrashed` and `EmptyTrash` remove
  it. Only the web app's delete calls it.
- **Uploads put in place when whole** (`vfs/webuploads.go`): an upload
  is written in the upload area, at the offset it has, then put at its
  path in one step. A name already there fails it, is replaced -- the
  old file goes to the trash first, so readers see one or the other --
  or is kept beside it. Uploads idle for a day are removed.
- **Search** (`vfs/find.go`): names with every word, any case, below a
  folder, only into folders the person may list.
- **The sweep** (`server/trash.go`): every hour, trash older than 30 days
  and idle uploads, in every open volume.
- **The API** (`httpapi/files.go`): the trash, uploads in pieces, search
  and zips, for volumes and for a share's user. Zips are built as they
  are sent: stored, ZIP64, links left out, files the person may not read
  listed in `NOT INCLUDED.txt`. Previews are served inline only for
  pictures, PDF, sound and video, with `nosniff`; the rest as text. All
  of it is quiet in the activity log.
- **The web app**: ticks and a toolbar for several entries, *Move to…*,
  *Download as zip*, the search box and its results, *Upload folder* and
  dropped folders, the *Replace*, *Keep both* or *Skip* question, pieces
  for files over 32 MiB that go on after a failure, the preview with
  *Previous* and *Next*, and the *Trash* page for volumes and shares.
- **Tests.** The volume's trash, uploads and search; the sweep; the API's
  routes; the web pages. On the bench, `TestSmokeTrashAndRestore`,
  `TestSmokeUploadResumed`, `TestSmokeZipDownload` and
  `TestSmokeSearchByName`.

## What was found

- **The trash's note is an attribute.** Attribute lists now leave out
  TritonDrive's own `user.tritondrive.*` names, so clients never see or
  copy them.
- **Browsers leave empty folders out of a picked folder.** *Upload
  folder* gets only the files, with their paths. A dragged folder can be
  walked, empty folders too. The ADR now says so.
- **On a phone** the toolbar for ticked entries ran off the screen, and
  search results and the trash hid where each item was. The toolbar now
  wraps, and the folder shows under each name.
- **Old clients replace.** Scripts and the bench `PUT` files with no
  `exists`, so that still replaces. The web app always says what it
  wants.
