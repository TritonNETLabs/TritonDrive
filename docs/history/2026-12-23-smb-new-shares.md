# 2026-12-23 — New shares came late over SMB, or not at all

The end-to-end bench could not mount a second-old share over SMB
(`TestSmokeVolumeRenamed`, "No such file or directory") once it ran
straight after a scenario that deletes its users. The test for that then
found a second fault: a client already connected could not open a new
share.

## What happened

- **A change made while Samba was told of another was missed.** The loop
  in `adapter/smb` took the channel that tells it of the next change only
  when it was done with the one before. Deleting a user with an SMB
  password has it list sessions with `smbstatus`, which takes a while; a
  share made meanwhile closed no channel anyone held, and reached Samba at
  the next change, or the next minute. A scratch test took 59 s.
- **Connected clients were not told of new shares.** SIGHUP reaches the
  smbd that listens. The one that serves each client keeps the
  configuration it began with: with plain Samba 4.19, a connected client
  was refused a new share for over a minute, when the trial ended, while a
  new connection opened it at once.

## What changed

- The channel is taken before Samba's files are written, at the start and
  at every change, so a change made meanwhile has them written again.
- After SIGHUP, `smbcontrol smbd reload-config` tells the smbd of every
  connected client. Their connections stay. If it fails, the log says so.
- ADR-0020, `layer3.md`, AGENTS.md and coverage SMB-11 say so.

## Tests

- `smb.TestChangeWhileUpdating` and `smb.TestSMBShareMadeWhileConnected`:
  each fails on the old code.
- The bench: `TestSmokeSMBShareAfterUserDeleted` and
  `TestSmokeSMBShareMadeWhileConnected`.
