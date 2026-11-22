# 2026-12-08 — Sign-in protection

Someone guessing passwords is now refused for a while: an address after
ten different wrong passwords, and an account from places it doesn't
know after ten for it. People see where they're signed in and sign out
other browsers. ADR-0057 records the design.

## What was built

- **The guard** (`auth/guard`). It counts wrong passwords by address (an
  IPv6 address by its /64) and by account, each different password once,
  in memory. Ten within 15 minutes block an address for an hour, or make
  an account refuse new places for 15 minutes. It keeps the latest 100
  wrong passwords and counts for Prometheus.
- **Every password check goes through it** (`server/signins.go`): web
  sign-in, unlocking after a restart, WebDAV, SFTP, the password asked
  again, and opening a private volume. A refused sign-in isn't checked.
  A right password records the address and browser as places the
  account knows, at most once an hour each.
- **Where requests come from** (`httpapi/peers.go`). `TD_TRUSTED_PROXIES`
  lists the proxies whose `X-Forwarded-For` is believed; a proxy that
  isn't trusted is warned of once. The web app gives each browser that
  signs in a `td_browser` cookie, kept 400 days.
- **Sessions** keep when they began and were last used, their address and
  browser (migration 14, with the `sign_in_places` table). The API lists
  them, signs one out, signs out every other, and lets an administrator
  sign a user out everywhere.
- **Refusals.** 429 `too_many` with `Retry-After` in the web app and over
  WebDAV; SFTP refuses as for a wrong password and logs why.
- **The web app.** *Settings → Where you're signed in* for everyone;
  *Settings → Sign-in protection* for administrators, with *Unblock* and
  *Lift*; *Sign out everywhere* in a user's menu.
- **An alert** ("Someone is guessing passwords", a warning) and four
  metrics.
- **Tests.** The guard's rules; the store's new records; the server's
  rules over every protocol; the API, proxies and statuses; WebDAV's 429;
  the daemon's option; the web app's pages. On the bench, three
  scenarios.

## What was found

- **A password remembered by WebDAV and SFTP didn't make a place known.**
  Their sign-ins are checked once and remembered for a while. A sign-in
  answered from that memory didn't record its address, so a client that
  only ever signed in that way stayed a new place: on the bench, ten
  wrong SFTP passwords from the client's address also made the account
  refuse that address. Answered from memory, a sign-in now records its
  place too (`server.TestSignInProtectionKnowsCachedPlaces`).
- **OpenSSH's client, under sshpass, sometimes sent a password twice on
  one connection,** so the bench's address was blocked a connection
  early. TritonDrive counted right: each try is the client's. The bench
  offers each password once and checks the block, not the count.
- **An administrator whose account refuses new places** can't confirm
  changes to the keys from a new place either: the password asked again
  counts as a sign-in. Kept: it is the same guess.

## Checked

- `make check` passes, but for one run of `nvme.TestCommandsAtOnce`,
  which timed out under the full run's load and passes alone. The web
  app's tests and build pass.
- On the bench, with the runner as the proxy:
  `TestSmokeSignInBlocksAnAddress` (the web app, WebDAV and SFTP),
  `TestSmokeSignInProtectsAnAccount` and `TestSmokeSignInSessions`.
