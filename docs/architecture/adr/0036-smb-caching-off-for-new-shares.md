# ADR-0036: New shares let SMB clients cache nothing

**Status:** Accepted — 2026-11-29. Amends ADR-0028, whose shares let SMB
clients cache unless set otherwise.

## Context

ADR-0028 kept SMB leases on and made turning them off a share setting:
Samba revokes a lease only when it learns of a conflicting open, and it
never learns of other protocols' changes -- kernel oplocks, which would
tell it, turn SMB2 leases off altogether.

The speed bench (phase 3 of `test/e2e/PLAN.md`) showed what that costs on
a share edited over several protocols.

- **A Linux SMB client never saw a change while it kept reopening the
  file.** It keeps a closed file's handle and lease for a second
  (`closetimeo`), so a reader reopening the file every 50 ms read the old
  content for as long as it went on.
- **A read right after the change could take old content from Samba.**
  The mount dropped the kernel's cache of the file on a goroutine of its
  own, after the change was acknowledged.

On the share with caching off every change showed within 10 to 70 ms.
TritonDrive's shares are meant to be edited over every protocol at once.

## Decision

- **A new share lets SMB clients cache nothing** unless asked: the JSON
  API's `smb_no_caching` defaults to true when left out of a new share,
  and a change that leaves it out keeps what the share had. The web app's
  box "Edited over SMB and other protocols at once" starts ticked for a
  new share; untick it for a share edited over SMB alone. Existing shares
  keep their setting.
- **Another protocol's change to a file's content waits, up to 100 ms
  (`DropWait`), for the mount to drop what the kernel cached of the
  file** before it is acknowledged, so a read through the mount right
  after it -- Samba's, for an SMB client -- sees it. Only a file the
  kernel may hold pages of waits: one the mount read or wrote since its
  last drop. A file written over another protocol that nobody read
  through the mount has nothing in the kernel to serve stale, so its
  writer is not held up for nothing: the wait comes inside the file's
  commit, under its lock, where every other write to the file waits
  behind it. The drops run on a goroutine apart from the
  replays of ADR-0030, which go through the mount and take longer: a
  change waits for drops alone, never for replays.

## Consequences

- SMB is slower on new shares: clients read and write through to the
  server. In the speed run `20261129-093537-speed` the Linux SMB client wrote 1 GiB at 13
  MiB/s on such a share against 39 on one that allows caching, read it
  cold at 39 MiB/s against 203, and fio's random 4 KiB reads managed about
  1,900 a second against 44,000.
- A share edited over SMB alone can let clients cache, as before.
- **Tests.** `server.TestSharesStartWithSMBCachingOff`,
  `fuse.TestOtherProtocolsContentReadsNewAtOnce`,
  `fuse.TestOnlyCachedFilesWaitForTheirDrop`, and the web app's share
  dialog tests.
