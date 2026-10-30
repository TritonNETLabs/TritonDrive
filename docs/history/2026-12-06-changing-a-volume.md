# 2026-12-06 — Changing a volume after it's made

A volume's protection, name and privacy were fixed when it was made. Now
its card changes all three: *Change protection*, *Rename* and *Make
private*. ADR-0052 records the design.

## What was found

- **Old copies were deleted at once.** Layer 1's `Migrate`, which nothing
  called yet, deleted a block's old shards right after storing it again.
  The pool's newest copy of its records, up to a snapshot interval old,
  could still name them. Now they stay as *former shards* for the grace
  of released blocks, at least an hour, and the hourly compaction deletes
  them.
- **Blocks waiting in the cache** still had the old protection. The move
  uploads them first, then looks once more, before it ends.
- **Locks went by the volume's name.** WebDAV, NFS and S3 kept their locks
  in memory by name, and the locks saved across restarts named it too. A
  rename would have dropped them. Now they go by the volume's id, which
  never changes, and a rename rewrites the saved records.
- **A private volume's key copies are sealed to its name.** A rename seals
  them again under the new name, which needs the key. So a locked private
  volume must be opened before it is renamed. The dialog says so.
- **A rename lost a move's progress.** A test caught it: the move's state
  went to the new name before its record did, and the move forgot it. Now
  the state follows the record.
- Changed after the browser check: the protection dialog marked the
  current choice " · now". It says " · current".
- Seen, not changed:
  - A single copy's card says "Survives 0 account losses", as before.
  - The Volumes page shows changes made elsewhere when it is opened again.
    While a volume moves it reloads every 5 seconds.

## What was built

- **Change protection.** The same choices as *Create volume*, those the
  pool can't give greyed out, with the room needed and the room there is.
  Less protection warns. New files get it at once; the files there move in
  the background, within the accounts' daily limits, through restarts, a
  locked private volume's too. The card shows "Moving to Mirror: X of Y",
  or why it waits. A stop for a problem that lasts half an hour sends an
  alert. Choosing the old protection again stops it.
- **Rename.** Shares, a private volume's key copies, a key change or move
  under way, Tang servers and saved locks follow the new name. A note
  saved first lets a restart finish it.
- **Make private.** A key of its own, copies for its holders, every file key
  wrapped again in the background. No data is uploaded again. The dialog
  says what it can't do: an old copy of the records and the recovery key
  still read the files as they are now.
- **API**: `PATCH /api/volumes/{name}` takes `profile` and `name`; `POST
  /api/volumes/{name}/private`; volumes report `moving`.
- **Bench**: `runner/volumes.go`, and five scenarios:
  `TestPoolProtectionChangeThenAnAccountWiped`,
  `TestPoolProtectionChangeThroughARestart`,
  `TestPoolProtectionChangePausesAtDailyLimits`, `TestSmokeVolumeRenamed`
  and `TestRecoveryVolumeMadePrivateAfterARestart`.

## Checked

- Go: `make check` three times, with the race detector. Web: 185 tests,
  the type check and the build.
- In the browser, on a node of its own with two disks:
  - *Change protection* on a single-copy volume: Mirror chosen, Triple
    mirror, Parity and Double parity greyed out ("needs 3 accounts"). With
    low daily limits the card showed "Moving to Mirror: 4.00 MB of 22.9 MB"
    and "Paused until Dec 6, 00:00 UTC".
  - Choosing Single copy again needed room for the 4 MB that had moved,
    warned about less protection, and moved them back.
  - *Rename* to "videos" worked. On the locked private volume it said
    "It's locked. Open it first, then rename it."
  - *Make private* asked first, with the limit stated; afterwards the menu
    had no *Make private*.
  - At phone width (375 px) the card's progress and the dialog fit.
- Bench, every scenario passed:
  - Pool (`20261205-220208-pool`), a volume of 258 MiB:
    - Changed to Mirror, it uploaded 516 MiB: the volume twice, once.
      With `drive-1` then wiped, every file read; repair wrote 88 MiB back.
    - Killed at 66 MiB of 258, it went on at 86 MiB after the restart. The
      whole move uploaded 520 MiB: it did not start over.
    - With limits for half the move, it paused at 98 MiB of 258 until
      00:00 UTC. Raised, the rest moved in 2 seconds.
  - Smoke (`20261205-220649-smoke`): through the rename, the SMB and NFS
    4.2 mounts read 8 of 8 files, the SMB file finished whole, the WebDAV
    lock held (423 without its token), and the web app read 8 of 8 under
    the new name.
  - Recovery (`20261205-220751-recovery`): made private with nothing
    uploaded; locked after the restart; the share user's WebDAV sign-in
    opened it and read 10 of 10, then SMB 10 of 10. After it opened, about
    1.2 MiB of records went up, against 12.5 MiB to write the files.
