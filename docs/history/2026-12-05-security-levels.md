# 2026-12-05 — Security levels: how TritonDrive unlocks after a restart

Until now a key file on the machine unlocked TritonDrive at every start, so
anyone who took the machine could read everything. Whoever sets it up now
chooses: Automatic, Your network (Tang), Administrator, or Recovery key
only, with service accounts or any user able to unlock it too at the
middle two. ADR-0049 records the design.

## What was found

- **An import took every slot in the pool's copy.** Recovery keys and
  passphrases are the only slots that go to the clouds, but a slot added
  there by someone with access to the buckets would have come back on
  import. An import now takes only those two kinds; the new kinds never
  leave the node.
- **Raising the level at setup** replaces the master key before there is a
  pool. The rotation has nothing to re-wrap and retires the old key at
  once.
- **In a narrow window, the setup card grew** to fit the recovery key's
  length and ran off the page: the sign-in column's grid track sized to
  its content. It is now held to the column, and the key wraps in full, to
  be written down.
- **Settings' key slots** showed the old slots after a level change until
  the page was opened again. They reload after a change.
- **A locked start logged two lines** that said different things. It now
  logs one, saying what unlocks it at that level.
- `/healthz` answers while locked, so Docker leaves a locked container
  running, as it should.
- **An import brought the old machine's level, or silently didn't.** The
  level is a setting, saved with the pool's records, and an import keeps
  the new machine's settings over the old ones. So a machine set up
  through the API, which records no level, took the old one; one set up
  in the web app, which does, kept its own without a word. Now the new
  machine always keeps its own level. When the old machine used another
  one, not *Automatic*, administrators see it at the top of every page
  and choose: switch to it, or keep this one's. A master key replacement
  the old machine still had to do no longer comes with the pool either.
- **On a phone, an alert's buttons squeezed its text** into a column one
  or two words wide. Below 520 px the buttons now go under the text.
- **`TestRotateKeys` read the newest volume snapshot** after a restart,
  taking it for the one it made. The schedule can take one as the pool
  opens, and with the start doing a little more, under `-race` it often
  had by then (6 runs in 40). The test now finds its snapshot by name.

## What was built

- `keys`: slot kinds `admin`, `service`, `user` and `tang` that stay on the
  node; `Keeper.SetWays` makes the node's slots what a level wants, in one
  write, or refuses with the reason; the level and every slot under
  `LocalMAC`; a keeper that starts locked when no slot opens, unlocked by
  `Unlock` or `UnlockSecret`.
- `server/security.go`: the level from `TD_SECURITY_LEVEL`,
  `TD_UNLOCK_ALSO` and `TD_TANG`, or the web app; the ways in kept in step
  as people, service accounts and Tang servers change; a master key
  replacement whenever ways in go; a locked mode that asks the Tang servers
  every 10 s and unlocks on a sign-in the level allows (web, WebDAV, SFTP),
  a service account's token, or a recovery key or passphrase. While
  locked, NFS clients wait, SMB and S3 refuse, and the API answers 503
  `node_locked`.
- Routes: `POST /api/unlock`, `GET/PUT /api/security`,
  `DELETE /api/security/imported`.
- The web app: setup's level, recovery key and Tang steps; the locked
  page; *Settings → Security level*; the new slot kinds under *Encryption
  keys*; the warning after an import.
- The daemon refuses `TD_KEK` with a level above Automatic, and starts
  locked, not stopped, when its key file is lost.
- The operations guide's *Security level* section, the variables in
  `configs/tritond.env.example` and `deployments/compose.yaml`.
- The bench's `TestRecoveryLevels` in the recovery suite.

## Checked

- The keys, server, httpapi and daemon packages' tests, with `-race`
  three times over.
- In a browser, against a node built from this tree: setup at
  Administrator, its recovery key saved; after a restart the locked page,
  a wrong password refused, the right one unlocking and signing in;
  raising to Recovery key only refused with one recovery key; lowered to
  Automatic, the key slots this machine and the recovery key, and a
  restart unlocking by itself.
- `make check` three times in a row, after the `TestRotateKeys` fix, and
  three times again after the import change.
- An import, against two nodes built from this tree sharing a folder
  pool: the old one at *Administrator* with service accounts; the new
  one, set up through the API, stayed at *Automatic* and reported the old
  level. In a browser, the warning on every page; *Switch to
  Administrator* opened with that level and its option picked; *Keep
  Automatic* ended it. Checked again at phone width after the alert fix.
- `20261204-222455-recovery`: 5 of 5. Raised to Your network in 0.88 s,
  the master key replaced. Killed and started again, it unlocked through
  Tang 53 ms after it started, and NFS 4.2 read all 10 files. With Tang
  stopped it stayed locked, the API answered 503, and an NFS 4.2 read
  waited; the administrator's sign-in unlocked it and the read finished
  6.2 s later, every file right. Back at Automatic, a restart unlocked by
  itself. The other recovery scenarios passed as before.
- `20261205-031340-recovery`, after the import change: 5 of 5, the level
  figures within 0.2 s of the run before. The new-machine scenario now
  raises the old machine to *Administrator* (1.49 s) before losing it.
  The new one imported the pool in 1.16 s, stayed at *Automatic*, showed
  the old level, and read every file the snapshots saw.
