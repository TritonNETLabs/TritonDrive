# 2026-12-14 — One WebDAV address for all shares

Someone with five shares wanted one network drive in Windows, with each
share a folder in it. WebDAV gave every share its own address, and its
top level, `/dav/`, answered 404, so Windows needed a drive per share.
SFTP's top level already listed the shares. ADR-0064.

## What changed

- **The top level lists the shares** (`adapter/webdav/top.go`): a
  read-only file system holding only the folders of the user's shares,
  served by the same WebDAV library as a share. Making, changing, moving,
  copying or locking anything there, or on a name directly in it, answers
  403 with a plain message. `PROPFIND` with `Depth: infinity`, or with no
  Depth, answers 403 `propfind-finite-depth`, so one request can't walk
  every share. A share whose folder is gone is left out.
- **`/dav` is answered** as `/dav/` is, not redirected (`cmd/tritond`).
  Before, the mux sent a 307, which a WebDAV client may not follow.
- **The web app** shows *All shares in one place* above the share cards on
  *Shares* and *My shares*: the address, a copy button and the Windows
  steps.
- **Docs**: ADR-0064; the operations guide (the address, and raising
  Windows' 50 MB limit for WebDAV files); `layer3.md`, `layer4.md`
  (L4-R27); coverage rows DAV-45, DAV-46 and WEB-225, and WEB-224 added to
  `TestBrowserVolumes` where it had been left out; the bench's README.

## Tests

- `webdav.TestTopLevelListsTheShares`, `TestTopLevelCannotBeChanged`,
  `TestTopLevelSignIn`; `webdav_test.go`'s old check that `/dav/` is 404
  now expects the 403 for a PROPFIND to every depth.
- `tritond.TestWebDAVTopLevelServed`: with the new mux line taken out, it
  failed with the old 307.
- Two web app tests for the card.
- The bench: `TestSmokeWebDAVTopLevel` (`toplevel_test.go`), with curl at
  `/dav/` and `/dav` and rclone. It compiles and vets. It was not run
  locally: the bench rebuilds its images.
- By hand, on a node built from this change with two shares, one
  read-only: curl listed both at `/dav/` and `/dav` as folders; a PROPFIND
  to every depth, MKCOL and PUT at the top level got 403; writing into the
  read-write share worked and into the read-only one got 403; a wrong
  password got 401. *Shares* showed the card above the shares, with no
  console errors.

## Not tested

Windows itself: no runner has it. Map the address on a Windows machine
once this is released.
