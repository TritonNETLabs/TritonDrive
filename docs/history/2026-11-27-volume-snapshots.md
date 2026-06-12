# 2026-11-27 — Volume snapshots

After SMB and NFS, the maintainer triaged what was left and chose volume
snapshots: the biggest gap in protecting data, now that Windows PCs can map
shares and ransomware can reach them. The plan and its security choices
were agreed before building; ADR-0021 records the result.

## What was decided

- **Snapshots are generations in the namespace**, not copies: taking one is
  a single small transaction; the first change to a record a snapshot can
  see keeps the old record, and its blocks, in a history table. Space grows
  with what changes, not with the volume.
- **Restores reference the snapshot's blocks**: instant, nothing uploaded,
  new inode ids (rule 14). In place, a "Before restore" snapshot comes
  first so a restore can be undone; `/` rolls the whole volume back.
- **Every volume has a schedule from the start** (24 hourly, 14 daily,
  8 weekly), existing volumes included.
- **Security choices**: quotas count live data only; snapshots are never
  deleted to make room; an optional per-volume lock that nobody, an
  administrator included, can get round, and that lowering the setting
  does not undo; management in the web app for administrators, logged.
- **Previous Versions over SMB** through Samba's `shadow_copy2` and a
  hidden directory in the FUSE mount, grant-checked on every request.

## What went wrong, and what it taught

- **Two mutations survived the first version of the conformance tests**:
  no test read an entry that had not changed since the snapshot (every
  check went through the history), and none checked a directory's time
  in a snapshot. Mutation-testing a copy of the store with eight broken
  variants found both; all eight are now caught. Worth doing for any
  bookkeeping that tests only reach through its own happy paths.
- **The first benchmark showed writes four times slower**, even without
  snapshots. Profiling showed the CPU 93% idle: the time was waiting on
  disk syncs, and the run had overlapped other Docker jobs (test suites,
  an image build, `npm ci`) on the same disk. Interleaved reruns on a quiet
  machine showed no difference without snapshots and about 12% with a
  snapshot every 50 writes. Benchmarks that sync to disk need a quiet
  machine and interleaved runs before any conclusion.
- **Debian's `samba` package does not bring `shadow_copy2`** with
  `--no-install-recommends`; `samba-vfs-modules` (about 2 MB) does.
- **go-fuse overrides inode numbers on getattr**, with a warning, unless
  they match the node's; snapshot nodes use go-fuse's automatic numbers
  and report none themselves, so they never meet the live files'.

## Checked

- `metatest` snapshot cases for every driver, the `vfs` snapshot, restore
  and schedule tests, the API and web tests, the FUSE and Samba tests.
- The SMB image end to end: see the final report of the session.

## Not done

- Snapshots over NFS, WebDAV and SFTP (a `.snapshots` folder); macOS has no
  Previous Versions, so Mac users restore from the web app.
- A per-snapshot "deleting this frees X" figure.
- Removing one file from every snapshot.
