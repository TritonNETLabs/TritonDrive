# ADR-0058: A second sign-in step

**Status:** Accepted — 2026-12-08. Adds a code from an authenticator app
to password sign-in (ADR-0051), with recovery codes, and app passwords
for WebDAV and SFTP. Wrong codes count in sign-in protection (ADR-0057).

## Context

A password is all it takes to sign in. Sign-in protection (ADR-0057)
slows down guessing, but a password someone already knows -- reused on
another site that leaked, or seen over a shoulder -- still gets in, to
every share and, for an administrator, to the whole NAS.

The usual answer is a second step: after the password, a code from an
app on the person's phone. Authenticator apps (Google Authenticator,
Microsoft Authenticator, 1Password and many more) all show the same kind
of code, TOTP (RFC 6238), from a secret added with a QR code.

Three things make it harder here:

- **WebDAV and SFTP clients** send a user name and a password, and
  nothing else. They can't ask for a code. If the password alone still
  works there, the second step protects only the web app.
- **Secrets are sealed at rest** with the node's key, so they can be read
  only once the node is unlocked. After a restart at the Administrator
  level (ADR-0049), the password unlocks the node first.
- **Private volumes open with the password** (ADR-0045): their keys come
  from it. Nothing else can open them.

With an identity provider, people sign in there, and it asks for its
own second step.

## Decision

**Anyone who signs in with a password may add an authenticator app.
Then the web app asks for its 6-digit code after the password, or for
one of ten recovery codes. WebDAV and SFTP take app passwords instead of
the password.**

- **Codes.** TOTP: HMAC-SHA-1, 6 digits, a new one every 30 seconds.
  The code before and after the current one are taken too, for clocks a
  little apart. A code works once: the node keeps the step of the last
  one used.
- **Turning it on.** *Settings → Second sign-in step*: the password,
  then a QR code (or a key to type in) for the app, then the app's first
  code. The node makes a 160-bit secret and keeps it sealed. The person's
  other browsers are signed out: they signed in without it.
- **Recovery codes.** Ten, shown once, 12 characters each from 31
  letters and digits that don't look alike. The node keeps a hash of
  each, and each works once. *New recovery codes*, with the password,
  replaces them all.
- **Signing in.** The password first, as before, through sign-in
  protection. If it is right and a code is needed, `/api/login` answers
  `{"next": "code", "pending": "…"}` and sets no cookie. The code -- or a
  recovery code -- goes to `/api/login/code`, which signs the browser
  in. A sign-in waits 5 minutes for its code. Five wrong codes end it:
  the password is asked again. Waiting sign-ins are kept in memory, at
  most 10,000, and keep the password, to open the person's private
  volumes once the code comes.
- **Wrong codes count as wrong passwords** in sign-in protection, by
  address and by account. Someone who has the password can't guess codes
  from one place for long.
- **After a restart** the password unlocks the node, as before; then the
  code is asked before the person is signed in. The code can't be
  checked first: its secret is sealed until the node is unlocked.
- **App passwords.** *Settings → App passwords* makes one for an app or
  device, named for it. It is random, 20 characters from the same 31 (99
  bits), shown once; the node keeps a hash. The list shows when and from
  where each was last used. *Delete* stops it at once. At most 50 each.
- **What app passwords open.** WebDAV and SFTP only. Not the web app,
  not unlocking the node, and not private volumes: their keys come from
  the password itself. Without a second step the password still works
  over WebDAV and SFTP too; with one, only app passwords do.
- **SMB, S3 and NFS are unchanged.** SMB passwords and S3 keys are
  random and separate already. NFS has no passwords.
- **Administrators.** The users list shows who has a second step. *Turn
  off second step*, with the administrator's password, is for someone
  who lost their phone and their codes.
- **Requiring it.** *Who must use a second step*: nobody, administrators
  or everyone, changed with the administrator's password. Someone who
  must and has none adds it as they next sign in: after the password,
  the QR code, the first code, then the recovery codes. They can't turn
  it off while it is required. Browsers already signed in stay signed
  in.
- **The way back in.** A login link made on the node (`tritond
  login-link`) skips the step: for an administrator who lost both phone
  and codes.
- **The password asked again** before key changes stays the password
  alone: the person is signed in already, with their code.
- **Not with an identity provider.** The provider asks for its own; the
  web app doesn't offer this.
- **Stored** in the system database (migration 15): the sealed secret
  and the last step on the user, and tables of recovery code and app
  password hashes. A pool imported on a new machine leaves them behind:
  the secret is sealed with the old node's key.

## Consequences

- **A lost phone and lost codes** need an administrator, who turns the
  step off. An administrator who lost theirs uses a login link on the
  node.
- **WebDAV and SFTP clients stop working** when the step is turned on,
  until they get an app password. Settings says so.
- **An app password doesn't open a locked private volume.** Someone opens
  it with their password, in the web app, first.
- **The node's clock must be right,** within a minute or so. Codes are
  refused otherwise. Docker and Kubernetes use the host's clock; keep NTP
  on.
- **Every sign-in asks for a code.** There is no "remember this browser".
  Sessions last 7 days, as before.
- **Codes can be phished,** like passwords: a fake page can ask for both
  and use them at once. Passkeys can't be; they are for later.

## Alternatives

- **Passkeys (WebAuthn) now.** They can't be phished. But they need
  HTTPS and a fixed name for the node, which many home NASes lack, and
  more code in the browser. Codes work everywhere. Passkeys can come
  next.
- **Codes by email or SMS.** Email needs a mail server set up; SMS needs
  a paid service and can be taken over. Left out.
- **Remember a browser for 30 days.** Fewer codes, but a stolen cookie
  would skip the step. Left out.
- **Keep the password working over WebDAV and SFTP.** Then a known
  password still reads every file: the step would guard only the web
  app.
- **App passwords that open private volumes.** Each would need its own
  copy of the person's private key. More to get wrong, and an app
  password is easier to leak than a password typed in. Left out.
- **Check the code before unlocking.** The secret would have to be kept
  unsealed on disk.
