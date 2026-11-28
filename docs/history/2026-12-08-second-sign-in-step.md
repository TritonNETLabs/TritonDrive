# 2026-12-08 — A second sign-in step

Anyone who signs in with a password can now add an authenticator app:
signing in then asks for its code after the password, or a recovery
code. WebDAV and SFTP apps use app passwords. Administrators can require
a step of administrators or everyone. ADR-0058 records the design.

## What was built

- **Codes** (`auth/totp`): TOTP as every authenticator app shows it,
  with the standard library; one step either side; the `otpauth://` link.
  The QR code is drawn with `rsc.io/qr`.
- **The store** (migration 15): the sealed secret and the last step used
  on each user; tables of recovery code and app password hashes. A pool
  import leaves them behind.
- **The server** (`server/secondstep.go`): a password sign-in for someone
  with a step waits, in memory, for its code; five wrong codes or five
  minutes end it. Wrong codes count in sign-in protection. Turning the
  step on and off, recovery codes, app passwords, the requirement, and an
  administrator turning someone's off. WebDAV and SFTP take app passwords
  first, and the password only without a step. After a restart the
  password unlocks the node and the code signs in.
- **The API** (`httpapi/secondstep.go`): `/api/login` and `/api/unlock`
  answer `next` and `pending`; `/api/login/code`, `/api/login/setup`,
  `/api/me/second-step…`, `/api/me/app-passwords`, and the
  administrators' routes. `401 start_again` asks for the password again.
- **The web app**: the code page after the password and after unlocking,
  with *Back*; adding the step at sign-in when required, with the
  recovery codes; *Settings → Second sign-in step* and *App passwords*;
  *Who must use a second step* for administrators; a *Second step* badge
  and *Turn off second step* in the users list.
- **Tests.** The codes against RFC 4226 and RFC 6238; the store; the
  server's rules; the API; the web pages. On the bench, three scenarios,
  the runner being the authenticator app.

## What was found

- **Settings is blank for an administrator on a fresh node.** Sign-in
  protection (ADR-0057) sent its latest wrong passwords as `null`, not
  an empty list, until there was one, and its section reads the list's
  length. Found in the browser check. It now sends an empty list, as it
  did already for blocked addresses and protected accounts, and a test
  checks all three on a fresh node.
- **After requiring a step,** the administrator's own *Turn off* stayed
  until the page was reloaded (the server refused it). The section now
  reloads.
- **The recovery codes page at sign-in** said "Save your recovery codes"
  twice. The note is left out there.

## Checked

- `make check` passes. The web app's tests (209) and build pass. After
  the fix above, the server, API and guard tests pass again.
- On the bench: `TestSmokeSecondStepSignIn`,
  `TestSmokeSecondStepAppPasswords` and `TestSmokeSecondStepRequired`.
- In a browser on a throwaway node: turning the step on with the QR code
  and a code, recovery codes, an app password, the users list, signing
  in with a wrong code then the right one, requiring it of everyone, and
  a user adding it at sign-in.
