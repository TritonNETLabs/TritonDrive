# 2026-12-14 — Write access given over SMB waited for a reconnect

A Windows user who could only read a share was made read-write. Copying a
file into it still failed: "Destination Folder Access Denied. You need
permission to perform this action."

## What happened

Samba decides whether a connection to a share is read-only when the
client opens the share, and keeps that through a reload. tritond rewrote
`write list` and reloaded smbd, but Windows still had the share open from
before, so Samba refused every write on that connection. A new connection
could write.

Taking access away was never affected: the FUSE mount checks grants on
every request (ADR-0020). Only access given was late, because Samba's own
check refuses before the mount is asked.

A throwaway test showed it first, against the unchanged code: a read-only
user's open smbclient session was refused a `put` before and after the
change, and a new session's `put` worked.

## What changed

- `adapter/smb`: the server remembers each share's users as Samba was last
  given them. A user who was read-only on a share and is now read-write
  has their SMB sessions ended, after smbd is told to reload, so their
  client reconnects to the new settings. Windows and Macs reconnect by
  themselves; a copy running at that moment stops. Users new to a share
  have no connection to it, so theirs are left alone, and so are everyone
  else's. The log says why a session ended.
- ADR-0020, `layer3.md` (L3-R8 and its tests), AGENTS.md, the operations
  guide (*Access changes*) and coverage SMB-13 say so.

## Tests

- `TestSMBWriteGivenWhileConnected`: a reader's session ends when they are
  made a writer, and a new session writes; a writer's session goes on.
  It fails on the old code (the reader's session runs on) and passes five
  times in a row with the race detector.
- The SMB package's tests pass with the race detector; gofmt and vet are
  clean.
