# ADR-0051: Web sign-in for users who aren't administrators

**Status:** Accepted — 2026-12-06. Builds on ADR-0015 (sign-in through an
OpenID Connect provider), ADR-0026 (owners and ACLs), ADR-0045 (private
volumes) and ADR-0049 (security levels). Changes Layer 4's sign-in
(L4-R1), file browser (L4-R6) and permissions (L4-R13), and adds L4-R19.

## The problem

- Only administrators could sign in to the web app with a password.
- With an identity provider (ADR-0015), everyone could sign in and see
  *My shares*. Without one, a user had no page at all. They couldn't see
  their shares or how to connect, make an SMB password or an S3 key, or
  open a locked private volume from a browser.
- To fetch one file, a person had to set up a network drive or an app.
- Nobody could change their own password. Only an administrator could set
  a new one.

## The decision

### Everyone with a password signs in

- `POST /api/login` lets in every user with a password. Administrators land
  on the dashboard, everyone else on *My shares*.
- Service accounts (ADR-0046) have no password, so they never sign in.
- With an identity provider, nothing changes: password sign-in stays off.
- When the node is locked after a restart (ADR-0049), a user whose sign-in
  the security level allows unlocks it, and is signed in, as an
  administrator is.
- Their sessions are like an administrator's: the same cookie, lifetime and
  CSRF header. The administrators' routes answer them `403 admin_only`.
- The sign-in page says "Sign in with your TritonDrive user name and
  password."

### The files of their shares

*Browse* on each share of *My shares* opens it in the web app's file
browser. Its routes are the administrators' file routes, by share name:

| Route | Does |
| --- | --- |
| `GET /api/me/files/{share}?path=` | Lists a folder |
| `GET /api/me/files/{share}/content?path=` | Downloads a file (ranges work) |
| `PUT /api/me/files/{share}/content?path=` | Uploads a file |
| `POST /api/me/files/{share}/mkdir` | Makes a folder, with any missing above it |
| `POST /api/me/files/{share}/move` | Renames or moves, within the share |
| `DELETE /api/me/files/{share}?path=` | Deletes |
| `POST /api/me/files/{share}/open` | Opens the locked private volume the share is on, with their password |

The file browser acts as the person, as WebDAV and SFTP do (ADR-0026):

- **Only the share's folder.** Paths start at the share's top. `..` stops
  there. A link that leads outside the share is not found. The share's top
  can't be moved or deleted.
- **Permissions apply.** An ACL that keeps them out over WebDAV keeps them
  out here. What they make is theirs.
- **Read-only means read-only.** A share they may only read refuses every
  change: `403 denied`, "You can only read this share."
- **A locked private volume** answers `403 volume_locked`. The page says the
  share is locked, and *Open* opens it with their password, by the share's
  name.
- **Nothing about the volume shows.** *My shares* doesn't say which volume
  a share is on, as before. Errors give paths as the share sees them, and
  the share's name where they would name the volume. Listings have no
  owners or groups. A share they can't use, or that doesn't exist, is
  "You have no share named …" (404).
- **Not for them**: versions (snapshots), restores, owners and permissions.
  Restores act as the server, so they stay with administrators.

### Changing your own password

*Settings → Password* asks for the current password, then the new one
twice. It is `POST /api/me/password` with `current` and `password`.

- A wrong current password is `403 denied`, after the same 200 ms wait as a
  wrong sign-in. The same password again, or one under 8 characters, is
  `400 invalid`.
- One database change does it all:
  - the new password's hash;
  - a new key pair for private volumes;
  - each copy of a private volume's key they hold, sealed again for the
    new key pair;
  - their other password sessions ended.
- Then this browser gets a new session, so it stays signed in. The password
  WebDAV and SFTP remembered for a moment is forgotten, so the old one
  stops working there at once.
- **Locked volumes still open.** The old password opens the old private
  key, which opens each copy. Nothing needs to be open for that. So a
  private volume locked at the time opens with the new password.
- With an identity provider, it is `409 conflict`: they change their
  password at the provider. Their share password is under *Share
  password*.
- An administrator who sets someone's password works as before. Without
  the old password, the user's copies are made again only for open
  volumes (ADR-0045). So a user who forgot their password opens a locked
  volume only once someone else has opened it.

## The API

| Route | Who | Answers |
| --- | --- | --- |
| `POST /api/login` | Anyone with a password | 200 and the user; 401 if wrong |
| `/api/me/files/{share}…` | Any signed-in user | As above; 404 for a share they can't use |
| `POST /api/me/password` | Any signed-in user | 200 and the user, with a new session cookie; 403, 400 or 409 as above |

## Not done now

- **Locking an account after wrong passwords, and limits on tries.** A
  wrong password costs 200 ms and a bcrypt check, as for administrators.
- Restores for users.
- A switch to keep one user out of the web app while their shares work.

## Consequences

- More people can reach the sign-in page. It guards against guessing as it
  did for administrators. Keep the node off the open internet, or behind a
  proxy that limits tries.
- The file browser has two kinds of place: a volume, for administrators,
  and a share, for everyone. The handlers are the same; the place decides
  the folder, whether writes are allowed, and how names show.
- Found in the browser check: the file browser kept the last folder's
  listing on screen when the next one failed to load, such as a locked
  share after an open one. Now a failed load shows no listing, and each
  share and volume gets a fresh page.
- At first, *Open* on a locked share used the administrators' route, which
  needs the volume's name. That meant *My shares* had to give the name,
  which it hides on purpose. So shares have their own *Open*, by the
  share's name.
- **Bench** (`20261205-111816-smoke`): the share user, signed in with their
  own password (*webapp user*), wrote, read and checked the smoke files as
  fast as the administrator (*webapp api*): 17.6 and 18.5 MiB/s written.
  Both listed folders of 100, 1,000 and 10,000 files, 10,000 in 0.03 s.
  `TestSmokeWebAppUserRules` checks the rules above end to end, with
  WebDAV: the password change, which seals the volume's key again, took
  0.18 s, and opening the locked volume with the new password 0.04 s.
  Run again with *Open* by the share's name (`20261205-205002-smoke`):
  0.16 s and 0.03 s.
- Tests: `server.TestChangePassword` (refusals; the change while a private
  volume is locked; copies sealed again; old sessions ended; a restart
  where the new password opens the volume), `TestSetupAndSessions` (a
  share-only user signs in), `TestSecurityAdmin` (a user who unlocks is
  signed in), `TestSSOPasswordsAndRolesAreOff` (no change with a
  provider); `httpapi.TestUsersInTheWebApp` (admin routes refused; only
  the share's folder, with `..` and a link leading out; error paths; ACLs;
  what they make is theirs; read-only refused), `TestOpenShare` (opened by
  the share's name, with nothing that names the volume),
  `TestChangeOwnPassword`,
  `TestSecurityRoutes`; the web app's `myfiles.test.tsx` and
  `App.test.tsx`.
