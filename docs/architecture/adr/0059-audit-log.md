# ADR-0059: An audit log

**Status:** Accepted — 2026-12-09. Records who changed what: every
change administrators make, the changes people make to their own
account, and web sign-ins. Administrators read it on the *Activity log*
page; each person sees their own account's.

## Context

Nothing records who changed what. A share that lost a user, a volume
made smaller, a second step turned off, a key slot removed: the node's
log has a line for some of these, and most don't say who. When something
goes wrong, administrators can't tell what happened or when. A person
whose password leaked can't see what was done with it.

The node takes about a hundred kinds of change, through the web app's
API, a service account's token, the command line (`tritond login-link`),
and work it does by itself.

## Decision

**Each change is recorded once it is made, in the node's database: when,
who, from where, a plain sentence, and what changed from what to what.
Entries are kept a year. Administrators see them all; each person sees
those about their own account.**

- **What is recorded.**
  - Every change an administrator makes: users, groups and service
    accounts; shares; volumes (made, renamed, resized, protection,
    snapshots, private, locked and opened, Tang, restoring files, file
    permissions, releasing a lock); disks; cloud accounts, the pool and
    its jobs; keys, Tang servers and how the node unlocks; alerts;
    sign-in settings and unblocking.
  - The changes people make to their own account: password, second step,
    recovery codes, app passwords, SMB password, S3 keys, the share
    password, and signing out sessions.
  - Web sign-ins and sign-outs, setting up the node, unlocking it,
    sign-in links made on the command line, and the addresses and
    accounts sign-in protection starts refusing.
  - Long jobs an administrator starts are recorded when they start, by
    the administrator, and when they finish, by TritonDrive.
- **What isn't.**
  - Files. Reading, writing, moving and deleting files, over any
    protocol or the web app's file browser, are not recorded. Restoring
    files from a snapshot and changing permissions are: they are
    administrators' changes.
  - Each WebDAV, SFTP, SMB, NFS, S3 and NVMe/TCP connection. Every one
    signs in; there would be far too many. Wrong passwords stay in
    sign-in protection (ADR-0057).
  - Changes that are refused, and things that only look: tests, checks,
    a speed test, scanning for pools.
- **Each entry** holds:
  - the time;
  - who: a user's or service account's name, or none for TritonDrive
    itself and the command line;
  - from where: the address, the protocol, and the browser;
  - an area: sign-ins, users, shares, volumes, disks, storage, security,
    or alerts;
  - an action code, such as `share.add`, for scripts;
  - a plain sentence, such as "Added share photos on volume family.";
  - the person it is about, if any, such as alice when an administrator
    turns off her second step;
  - what changed, each as a name with its old and new value.
- **Secrets are never written down:** passwords, keys, tokens, codes,
  client secrets. The entry says what changed, without the value.
- **Who acts** comes with the request: the API puts the signed-in user
  in the request's context, next to its peer (ADR-0057), and the server
  reads both when it records. One function writes every entry, in the
  server, so a change made by the API, a service account or the command
  line is recorded the same way. An entry is written after its change,
  in a transaction of its own.
- **Nothing goes unrecorded by mistake.** The API counts the entries
  each request writes. A change request that works but wrote none is
  logged as a warning, and fails the tests, unless its route is listed
  as one that changes nothing worth recording. Every new route has to
  choose.
- **Kept a year.** Older entries are removed each day. Each entry is
  also written to the node's log, one line with each field, for a log
  collector to keep longer.
- **It stays with the node.** The database's snapshot in the pool
  carries it, but importing a pool leaves it out, like sessions and
  locks.
- **Administrators** read it on a new *Activity log* page: newest
  first, filtered by person, area and dates, with a text search, and
  *Download CSV*. `GET /api/audit` lists entries, a page at a time;
  `GET /api/audit.csv` downloads them.
- **Each person** sees *Recent activity on your account* in Settings:
  the last 30 days of entries made by them or about them, since their
  account was made (`GET /api/me/activity`). An administrator turning
  off their second step shows up there, so does a sign-in they didn't
  make.

## Consequences

- **Someone with the database can change it.** Entries can't be edited
  or deleted in the app, but the database file is not signed. A log
  collector that gets each entry as it is written is the copy to trust.
- **A crash between a change and its entry** loses the entry. The
  change is made first, so the log never shows a change that didn't
  happen.
- **Names are kept as they were.** An entry says "alice" even after
  alice is deleted. A new user named alice sees only entries from after
  her account was made.
- **The database grows** by a few hundred bytes for each change. A
  busy node with a thousand changes a day keeps about 100 MB for a year.
- **File activity needs something else.** Shares' own logs (Samba's
  full audit, for one) are out of scope.

## Alternatives

- **Record in the API, from each request.** Simple, but it would say
  "PUT /api/shares/photos", not what changed, and miss the command line
  and the node's own work.
- **A chain of hashes,** so that a changed or removed entry shows. It
  proves nothing once someone can rewrite the whole chain, which anyone
  with the database can. Sending entries off the node does it better.
  Left out.
- **Send entries to syslog or a SIEM.** The lines in the node's log
  already reach any log collector. Left out.
- **Record files too.** Far too many entries, and SMB, NFS and NVMe/TCP
  would each need their own hooks. Left out.
- **A setting for how long entries are kept.** A year fits most needs,
  and the log lines can be kept longer elsewhere. Left out.
