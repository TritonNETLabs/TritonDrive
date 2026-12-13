# ADR-0064: One WebDAV address for all of a person's shares

**Status:** Accepted — 2026-12-14.

## Context

Each share has its own WebDAV address, `/dav/<share>/`, and the top level,
`/dav/`, answered 404 "no such share". So someone with five shares mapped
five network drives in Windows, one per share. SFTP already does better:
its top level lists the shares the user may use, each a folder, so one
connection reaches them all. Windows can't map SFTP without extra
software, and SMB needs the `-smb` image, which runs as root with
`/dev/fuse` and `CAP_SYS_ADMIN` (ADR-0020). WebDAV is the one protocol
Windows maps with nothing installed.

Windows' client may ask for a path without its trailing slash, and the
daemon's mux answered `/dav` with a redirect to `/dav/`, which a WebDAV
client may not follow.

## Decision

The WebDAV top level lists the user's shares, as SFTP's does.

- **What it lists.** `PROPFIND /dav/` with `Depth: 0` describes the top
  level; with `Depth: 1` it adds a folder for each share the user may use,
  under the share's name, with the share's folder's modified time. A share
  whose folder is gone is left out, as SFTP leaves it out. Read-only shares
  are listed like the others. Someone with no shares sees an empty folder.
- **Nothing changes there.** Making a folder or a file, deleting, moving,
  copying, locking or setting properties at the top level, or on a name
  directly in it, answers 403 with a plain message. A share can't be
  renamed or deleted from it either: a request for a share's own folder
  still goes to the share, which refuses that.
- **Never every share at once.** `PROPFIND` with `Depth: infinity`, or
  with no Depth, which means infinity (RFC 4918, 9.1), answers 403 with
  `propfind-finite-depth`: otherwise one request would walk every file of
  every share.
- **Everything else is as before.** The same sign-in, the same
  wrong-password limits (ADR-0057). Requests inside a share go to the share,
  whichever address the client was given. `OPTIONS` answers as a share's
  does; `GET` of the top level has nothing to give (405).
- **`/dav` is answered, not redirected**, with the same handler as `/dav/`.
- **The web app** shows the address, on *Shares* for administrators and
  on *My shares* for everyone else: *All shares in one place*, with a
  copy button and the Windows steps. It shows nothing until there is a
  share.

The top level is served by the same WebDAV library as a share, over a small
read-only file system that holds only the list of shares
(`adapter/webdav/top.go`).

## Consequences

- One mapped drive reaches every share someone can use, and new shares
  appear in it without mapping again.
- Windows' own WebDAV limits still apply to the files: by default it
  refuses files over about 50 MB (a registry setting raises that to 4 GB,
  its most), and it sends passwords only over HTTPS. The operations guide
  says how.
- Share names are visible to whoever signs in, as they already were over
  SFTP and in the web app; nobody sees a share they can't use.
- Top-level requests are not counted in the per-share metrics: they belong
  to no share.

## Tests

`webdav.TestTopLevelListsTheShares`, `TestTopLevelCannotBeChanged`,
`TestTopLevelSignIn`; `tritond.TestWebDAVTopLevelServed` (fails with the
old mux's 307); the web app's "All shares in one place" tests; and the
bench's `TestSmokeWebDAVTopLevel`, with curl and rclone. Windows itself
isn't in CI: map the address on a Windows machine to check it.
