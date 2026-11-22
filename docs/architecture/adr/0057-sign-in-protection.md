# ADR-0057: Sign-in protection

**Status:** Accepted — 2026-12-08. Guards the password checks of web
sign-in (ADR-0051), unlocking (ADR-0049), WebDAV and SFTP (Layer 4).
Adds a list of sessions to the web app.

## Context

Until now each wrong password only waited 200 ms. Someone patient could
try passwords for as long as they liked, over the web app, WebDAV or
SFTP, and the operations guide said to keep TritonDrive off the open
internet. People put it online anyway, behind a proxy, to reach their
files from a phone.

Locking an account after some wrong passwords is the usual answer, and
the wrong one: anyone who knows a user name can then lock its owner out,
again and again. What should stop is the guesser, not the owner.

Two kinds of guessing look different:

- **From one place, many passwords.** A script on one machine trying
  common passwords, often for many user names.
- **For one account, from many places.** A botnet trying one account's
  password a few times from each of thousands of addresses.

Clients also send a wrong password on their own: a phone with an old
password tries it again every few minutes, for weeks.

## Decision

**Ten different wrong passwords from one address within 15 minutes block
that address for an hour. Ten different wrong passwords for an account
from places it doesn't know make it refuse new places for 15 minutes.
The same wrong password again doesn't count.**

- **Per address.** Ten different wrong passwords from one address within
  15 minutes block it for an hour, even with the right password. An IPv6
  address counts by its /64, which one machine can fill. While an
  address is blocked, a password not tried before starts the hour again;
  the same one doesn't.
- **Per account.** Ten different wrong passwords for an account from
  places it doesn't know make it refuse new places for 15 minutes. A
  place it knows is an address it signed in from in the last 30 days, or
  a browser that signed in before: the web app gives each browser a
  random `td_browser` cookie when it signs in, kept 400 days, and the
  database keeps its hash. So the owner still signs in from home, or on
  their own laptop anywhere, while someone else guesses. User names that
  don't exist are counted the same way, so the answer doesn't tell which
  exist.
- **The same wrong password doesn't count again.** A phone retrying an
  old password counts once, and doesn't block its owner's home. To tell,
  TritonDrive keeps a keyed hash of each wrong password for 15 minutes:
  HMAC-SHA-256 with a key made at each start. It never keeps the
  password.
- **What counts.** Every password check: web sign-in, unlocking after a
  restart (with a password or a recovery key or passphrase), WebDAV,
  SFTP, the password asked again before changing keys, and opening a
  private volume. A recovery key counts for the address only.
- **What doesn't.** SMB passwords and S3 keys are random, 128 bits or
  more, and can't be guessed. NFS has no passwords. `tritond login-link`,
  run on the node, is never refused: it is the way back in.
- **Refused.** The web app answers 429 `too_many` with `Retry-After` and
  a message: "Too many wrong passwords from here. Try again in 52
  minutes." For an account: "Too many wrong passwords for this account
  from new places. Try again in 15 minutes, or sign in where you have
  before." WebDAV answers 429 with `Retry-After`, without asking for a
  password again. SFTP refuses as for a wrong password, and the log says
  why. A refused sign-in isn't checked, so it costs no password hashing.
- **Proxies.** Behind a reverse proxy, every request comes from the
  proxy's address. `TD_TRUSTED_PROXIES` lists the proxies, addresses or
  networks, whose `X-Forwarded-For` TritonDrive believes. It reads the
  header from the right, through trusted proxies, and takes the first
  address that isn't one: what comes before it, anyone could have
  written. A request with `X-Forwarded-For` from a proxy that isn't
  trusted is warned of once in the log, and in Settings.
- **In memory.** Counts and blocks are in memory: at most 10,000
  addresses and 10,000 names at once, the oldest dropped first. A restart clears them.
  The places each account knows, and each session's address, browser,
  start and last use, are in the system database (migration 14).
- **Where you're signed in.** *Settings* lists the browsers someone is
  signed in on: which browser, from where, since when, last used. They
  sign out one, or every other one. An administrator signs a user out
  everywhere from the users list.
- **Sign-in protection** in *Settings*, for administrators: the blocked
  addresses with *Unblock*, the accounts refusing new places with
  *Lift*, the latest wrong passwords, and the trusted proxies.
- **An alert.** "Someone is guessing passwords", a warning, names the
  blocked addresses and accounts. It is fixed once nothing is refused.
- **Metrics.** `tritondrive_signin_wrong_passwords_total` and
  `tritondrive_signin_refused_total` by protocol;
  `tritondrive_signin_blocked_addresses` and
  `tritondrive_signin_protected_accounts`.

## Consequences

- **Neighbours share a block.** People behind one address -- an office,
  a mobile network's NAT -- are blocked with a guesser among them, for an
  hour, or until an administrator unblocks it.
- **A guesser can make an account refuse new places,** for 15 minutes at
  a time, as often as they like. Its owner still signs in where they
  have before. On a new laptop in a hotel they wait, or ask an
  administrator to lift it. An administrator in that place can't confirm
  changes to the keys either: the password asked again counts as a
  sign-in.
- **Behind a proxy that isn't trusted,** everyone has the proxy's
  address, and ten wrong passwords by anyone block everyone for an hour.
  The warning names the proxy; the operations guide says to trust it.
- **Trusting too much** lets anyone choose their address: a network in
  `TD_TRUSTED_PROXIES` that clients are also in can write
  `X-Forwarded-For` themselves. List only the proxies.
- **A restart** clears every block, and gives a guesser ten more tries
  from each address.
- **The numbers are fixed:** 10 tries, 15 minutes, an hour, 15 minutes,
  30 days. Nobody has asked to change them.
- **Second factors** -- a passkey or a one-time code -- are not part of
  this. With them, app passwords for WebDAV and SFTP clients are needed
  too.

## Alternatives

- **Lock the account.** Anyone could lock anyone out, administrators
  too.
- **A CAPTCHA.** It needs a third party's service or a lot of work, and
  WebDAV and SFTP clients can't answer one.
- **Keep blocks in the database.** They would survive a restart, but each
  wrong password would be a write, and a guesser could fill the database
  with them. Memory is bounded.
- **Count every wrong password,** repeats too. A phone with an old
  password, retrying, would block its own home within the hour.
- **Leave it to fail2ban** on the host. It isn't there in Docker or
  Kubernetes, doesn't see through a proxy, and can't let a known browser
  in. The log lines are there for it, if wanted.
- **Settings for the numbers.** Left out until someone needs them.
