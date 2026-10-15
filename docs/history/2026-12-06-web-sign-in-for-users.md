# 2026-12-06 — Web sign-in for users

Only administrators could sign in to the web app with a password. Now
everyone with a password can. They browse their shares' files in the
browser and change their own password. ADR-0051 records the design.

## What was found

- **A failed folder showed the last one's files.** In the browser check,
  going from an open share to a locked one showed "This share is locked"
  above the open share's files. The page keeps the last good answer when a
  reload fails. Now a failed load shows no listing, and each share and
  volume gets a fresh page. Administrators' volumes had the same issue.
- **Open needed the volume's name.** *Open* on a locked share first used
  the administrators' route, which takes the volume's name. *My shares*
  hides that name on purpose: a share's users needn't know which volume
  it is on. Giving it broke an older test. Now a share has its own *Open*,
  by the share's name, and its errors give the share's name too.
- **Signing in opens locked volumes.** A password sign-in, to the web app
  or over WebDAV, opens the user's locked private volumes. So the bench's
  rules scenario checks the volume is still locked before anything signs
  in with the new password.
- **Folder permissions don't reach the files inside by themselves**, as
  before (ADR-0026): a file with no permissions of its own is open to
  everyone the share lets in, even in a folder that keeps them out. Users
  now see this in the web app too. *Replace below* in the Permissions
  dialog sets the files inside as well.
- **Restores act as the server**, with no permission checks. So they stay
  with administrators.
- Seen, not changed:
  - A wrong password in the *Open* dialog says "access denied: wrong
    password". Administrators saw the same before.
  - Deleting a share of an open private volume starts a key change. When
    the bench then deleted the volume, the log said the change "goes on
    when the volume is next open". Nothing is left behind: the volume's
    keys and its key-change record go with it.

## What was built

- **Sign-in** for every user with a password; service accounts have none.
  A user who unlocks the node is signed in too. Nothing changes with an
  identity provider.
- **Share files**: `/api/me/files/{share}` lists, downloads, uploads, makes
  folders, moves and deletes, as the user, inside the share's folder. It
  also opens the share's locked private volume, by the share's name.
  Read-only shares refuse changes. Errors give paths as the share sees
  them. The web app's *Browse* on *My shares* opens it, with no versions,
  owners or permissions.
- **Your own password**: *Settings → Password*. One database change sets
  the new password, seals the user's private-volume key copies again for
  it, and ends their other sessions. This browser stays signed in.
- **Bench**: a *webapp user* client, and `TestSmokeWebAppUser`,
  `TestBrowseListingsWebAppUser` and `TestSmokeWebAppUserRules`.

## Checked

- Go: the server and httpapi tests. Web: 181 tests, and the build.
- In the browser, on a node of its own, as the user bob:
  - He signs in and lands on *My shares*. Each share has *Browse*.
  - photos lists only what is inside the share, with no owner column. A
    new folder he made shows as his to the administrator.
  - papers says *Read only*. Downloads work; an upload is refused with
    "You can only read this share."
  - vault, on a locked private volume, says so and shows no files. *Open*
    says "Open vault", by the share's name, with no recovery-key hint. A
    wrong password is refused; his opens it. Nothing names the volume.
  - *Settings → Password* changed his password. A second session of his
    was signed out. The old password failed to sign in and over WebDAV;
    the new one worked. With the volume locked again, *Open* refused the
    old password and opened it with the new one.
  - At phone width (375 px): *My shares*, the file list and the password
    form fit, with nothing wider than the screen.
- Bench (`20261205-111816-smoke`, 5 of 5 passed):
  - The smoke files through *webapp user*: 17.6 MiB/s written, 247 MiB/s
    read, next to the administrator's 18.5 and 234.
  - Folders of 100, 1,000 and 10,000 files listed; 10,000 in 0.03 s, as
    for the administrator.
  - The rules scenario: the password change, which seals the volume's key
    again, took 0.18 s; opening the locked volume with the new password
    0.04 s.
- Bench again, after *Open* moved to the share's name
  (`20261205-205002-smoke`, 1 of 1 passed): 0.16 s and 0.03 s.
- `make check` three times: all passed.
