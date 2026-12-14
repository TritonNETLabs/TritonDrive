# 2026-12-15 — A save returns once it is in the accounts

Protection first, stage 2 of 2: nothing a program was told is saved may be
lost with the machine.

## What happened

After stage 1 (ADR-0066) the pool's records reached the accounts within
seconds, but a save did not wait for them. A sync, a close or an upload
returned once its data was on the node's disk: blocks a sync left waiting
(ADR-0035), small blocks waiting for a pack (ADR-0022), small writes in
the write log (ADR-0054), and the records naming all of them. Deployments
treat that disk as one that can go at any time.

Asked before building: every finished file waits, not only syncs; and a
per-volume *Faster saves* choice keeps the old promise, off by default,
existing volumes included.

## What changed

- `blockstore.Saver`, `stack.Saving`: a save takes a ticket, the number of
  the next cut, which the journal cuts at once but no sooner than a second
  after its last (`JournalOptions.Gap`). The wait uploads the save's blocks
  (`Cache.Settle`, packs included) and returns once that cut's batch and
  every one before it are in the accounts, or the epoch's first snapshot
  holds them. It outlives a journal that stops, when another will run, and
  ends with the stack (`ErrClosed`); the server's `switchStore` retries on
  the next stack.
- `vfs`: a sync, flush or close of a handle that wrote commits without
  waiting, stores what earlier syncs left, takes a ticket and waits after
  letting go of the handle, at most `Options.SaveWait` (30 s), then
  `ErrNotSaved`. Commit generations keep one handle's save from clearing
  what another's commit needs. `CommitContext` is a commit that isn't a
  save: the mount's commit when a writer pauses, a disk's new piece.
  `Volume.Save` (a folder's fsync) waits for the records. An upload's
  file, written aside, closes without a save (`CloseUnsaved`);
  `FinishUpload`, and S3 once it has placed an object, save the whole file
  and its new name (`SaveFile`).
- Faster saves: `fast_saves` in the namespace (migration 10),
  `FS.SetFastSaves`; those volumes keep ADR-0035 and ADR-0054. The FUSE
  mount answers a folder's fsync.
- `server`: `SetVolumeFastSaves` (audit `volume.saves`), the pool's
  `fast_saves`, each volume's save waits, metrics `save_waits_total`,
  `save_wait_seconds_total`, `volume_fast_saves`. A journal that should run
  and doesn't shows in the pool's changes and its alert (`journalOff`).
- API: `PATCH /api/volumes/{name}` with `fast_saves`; `fast_saves` and
  `saves` on volumes; `503 not_saved` for a save that ran out of time.
- The web app: *How it saves* on a volume's menu, a *Faster saves* badge,
  a line on each card ("Saves wait about 0.8 s for your accounts"), and a
  line on the pool page naming volumes with faster saves.
- The bench: `TestRecoveryLostMidCopy` expects back every file the copy
  finished, and the import to get within half a minute of the loss.
- ADR-0067; status notes on ADR-0022, 0035, 0054 and 0066; `layer1.md`,
  `layer3.md`, `layer4.md`, AGENTS.md, the operations guide (*When a save
  is done*, *How it saves*, small files, disks, the CSI driver, metrics),
  coverage POOL-87 and POOL-130, PLAN.md.

## Choices

- **A gap of a second between cuts.** Saves made together share a batch;
  under constant saving it is still 86,400 batches a day per copy.
- **30 seconds, then an error.** A program told nothing goes on waiting;
  SMB clients give up on a request after about that long.
- **Renames, deletes and new folders don't wait.** Unpacking an archive
  would wait for every entry. A save after them carries them.
- **Every volume waits, unless set otherwise**, existing ones included:
  safe by default, with a warning wherever faster saves are on.

## Found while building

- Uploads by S3 and the web app write the file aside and rename it into
  place. The data waited, but not the rename: a machine lost in the next
  second would have kept the file only in the upload area. Waiting for
  both made an upload wait twice, 1.8 s on a local node; and a web app
  upload sent in pieces waited for each. Now writing aside doesn't wait,
  and putting it in place saves the whole file once: 0.8 s.
- Packing no longer helps a program saving small files one at a time: each
  save sends its own pack. In `TestSmallFilesOverASlowProvider`, 40 files
  of 20 KiB one after another, 50 ms a request, took 39 s, each its own
  block; with faster saves, 0.8 s in 2 blocks. The second between cuts is
  most of it. The test now checks packing on a volume with faster saves.

## Tests

- New: `stack`'s save tests (a save waits for its batch, saves share one,
  blocks go up at once, the first snapshot, a stopped journal, a closed
  stack, the journal cutting for saves through accounts going offline);
  `vfs`'s (sync, flush, close, faster saves, giving up, a commit that isn't
  a save, a shared handle, a folder, an upload put in place); `metatest`
  `SetFastSaves`; `server.TestSavedFilesOutliveTheMachine`,
  `TestVolumeFastSaves`, `TestJournalOffShows`;
  `httpapi.TestVolumeFastSavesRoutes`; web `saves.test.tsx`.
- gofmt and vet are clean, for the bench too. Every Go package passes with
  the race detector (43); after the last change, the server, every
  adapter, the daemon and `vfs` again. The web type check and its 257
  tests pass.
- On a node built from this tree, in the browser: a volume's save line,
  *How it saves* with its warning, the badge, the pool page's line and
  the activity log. Six 30 KB uploads through the API took 0.8 s each,
  one save apiece.

## Left for the bench

`TestRecoveryLostMidCopy` (weekly recovery suite) now expects every
finished file. Every scenario that copies one file at a time is slower:
about a second a file (two round trips since ADR-0068, the same day:
`2026-12-15-quicker-batches.md`). The smoke suite writes 24 files per client, about
five minutes more on each push. `TestLossThrottlingStorm` writes while
accounts refuse: a save that can't get through in 30 seconds now fails.
The speed suite will show the cost for each protocol.

## Next

Speed, now that protection comes first: uploads in parallel, then bigger
blocks. A small file's data inside its batch would save one round trip
per save.
