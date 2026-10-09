# ADR-0049: Security levels: how TritonDrive unlocks after a restart

**Status:** Accepted — 2026-12-05. Builds on ADR-0044 (key slots),
ADR-0045 (private volumes), ADR-0046 (service accounts) and ADR-0048 (Tang
servers). Amends Layer 2's key management (L2-R9) and Layer 4's setup
and sign-in (L4-R1) and recovery (L4-R7). Where the build differs from the proposal, this
text says what was built; [What changed while building it](#what-changed-while-building-it)
lists those places.

## The problem

- TritonDrive encrypts everything with its master keys.
- Today a key file on the machine unlocks them at every start. Nobody needs
  to be there.
- So anyone who takes the machine, or copies its disk, can read everything.
- Some setups are fine with that. The disk is already encrypted, or the
  machine is in a locked room.
- Others are not. The machine is shared, or easy to take.
- One fixed choice can't suit both. Whoever sets TritonDrive up should
  choose.

## The decision

### Four levels

| Level | After a restart | If someone takes the machine or its disk |
|---|---|---|
| 1. **Automatic** | Unlocks by itself. | They can read everything. |
| 2. **Your network** | Unlocks by itself while it can reach your Tang server. If it can't, it waits for an administrator. | It stays locked once it's away from your network. |
| 3. **Administrator** (recommended) | Waits for an administrator to sign in. | It stays locked. They would have to guess an administrator's password. |
| 4. **Recovery key only** | Waits for a recovery key or passphrase. | It stays locked, even if they know a password. |

- A recovery key or passphrase unlocks TritonDrive at every level.
- No level turns encryption off. Files are always encrypted before they
  leave the machine. The copy of the keys in the clouds always needs a
  recovery key or passphrase.
- The level only decides how well this machine's own disk is protected.

### Two extra options, for levels 2 and 3

- **Service accounts can unlock it.** A service account's client, such as
  the CSI driver (ADR-0047), unlocks TritonDrive when it connects. Useful
  when nobody is around after a restart.
- **Any user can unlock it.** Any user's sign-in unlocks it, not only an
  administrator's.

Both are off by default. Each adds people who could read everything from a
copy of the disk, with their own password or token. Once TritonDrive is
unlocked, each person still sees only their own shares.

Which sign-ins can unlock it:

- The web app, WebDAV, SFTP and a service account's token can.
- SMB, NFS and S3 can't. They never send the password itself.

### While it is locked

- The web app shows *TritonDrive is locked* in place of sign-in or setup.
  It looks again every few seconds.
- No files or shares are served until it unlocks.
  - NFS clients wait. Every client a share lets in is told to try again
    later (NFSv4 `DELAY`, NFSv3 `JUKEBOX`), not only those of shares set to
    wait (ADR-0046). A new NFSv3 mount fails until then.
  - SMB refuses every sign-in. S3 refuses every request: its keys' secrets
    are sealed with the master keys.
  - A WebDAV or SFTP sign-in that is allowed to unlock it does, then
    carries on.
  - The web API answers `503 node_locked`, except for the state, setup,
    sign-in and `POST /api/unlock`.
- Signing in still works, because it doesn't need the master keys. So the
  right sign-in unlocks it.
- Once unlocked, everything starts as it does today. Private volumes stay
  locked until their own holders open them, as now (ADR-0045).
- If the storage pool doesn't open once unlocked (an account doesn't
  answer), TritonDrive stays unlocked and tries again every 10 seconds. The
  web app says why.

### Where the level is set

- **In the Docker settings**, with environment variables. These win. The
  web app shows the level but can't change it. Someone who gets into an
  administrator's account can't lower a level the operator chose.
- **Otherwise in the web app.** First-run setup asks, with *Administrator*
  picked. *Settings → Security level* changes it later, with your password.
- A data directory with no level stays at **Automatic**, which is what it
  did before, until someone chooses one. That covers data directories from
  before levels, and setups made through the API alone.

| Variable | Values | Default |
|---|---|---|
| `TD_SECURITY_LEVEL` | `automatic`, `network`, `admin`, `recovery` | None: the web app chooses. Automatic until it does |
| `TD_UNLOCK_ALSO` | `services`, `users`, or both, comma-separated. Levels `network` and `admin` only. | Neither |
| `TD_TANG` | The Tang servers for level `network`: `http://tang.lan#<thumbprint>`, comma-separated. The thumbprint is what `tang-show-keys` prints. | None: add them in Settings |
| `TD_KEK` | Where the key file is, for level `automatic`, as now | `kek.key` in the data directory |

`TD_KEK` with any level other than `automatic` is refused at start, with a
message saying why. So are `TD_UNLOCK_ALSO` or `TD_TANG` without a level,
and a Tang server without its thumbprint.

At start, TritonDrive adds each `TD_TANG` server it doesn't have yet,
checking that the server's signing key has that thumbprint.

### How a level works

- Each way in is a key slot (ADR-0044): a locked copy of the master keys
  that one secret opens.
- A level is only a choice of which slots exist:
  - **Automatic:** the key file's slot, as today.
  - **Your network:** one slot per Tang server, tied to it as in ADR-0048.
    Plus the administrators' slots, for when no server answers.
  - **Administrator:** one slot per administrator, for the key their
    password already makes (ADR-0045). An administrator who signs in
    through an identity provider gets one once they make a share password,
    and unlocks it with that.
  - **The options:** one slot per service account, for its token. One slot
    per user, for their password.
  - **Every level:** the recovery keys' and passphrases' slots, as now.
- The new slots stay on this machine. Only recovery keys and passphrases go
  in the pool's copy in the clouds, as now. An import takes only those,
  even from a copy someone has added slots to.
- The level is stored with the slots, under a check made with the master
  keys. Editing either in the file unlocks nothing: only a slot opens the
  keys, and a table changed without the keys is refused when it is next
  unlocked.

### Changing the level

1. **A change only happens while TritonDrive is unlocked.** From the web
   app, it always is. A new value in the Docker settings applies at the
   next start, after TritonDrive is unlocked the old way. Nobody can lower
   the level without being able to unlock it. Until it can apply, Settings
   says *Waiting to switch to …* and why.
2. **The new way in comes first.** TritonDrive seals the master keys for
   the new ways in and drops the old ones in one write of the slots. There
   is never a moment with no way in. The master key's replacement (rule 4)
   is recorded first, so if TritonDrive stops before it ends, the next
   start does it.
3. **Lowering the level, or turning an option on,** only adds ways in.
   Lowering to *Automatic* also drops the other ways in on this machine:
   the key file opens everything by itself, so they add nothing, and no
   replacement follows.
4. **Raising the level, or turning an option off,** removes ways in. Then
   TritonDrive replaces its master key (the rotation in ADR-0044).
   - Removing alone isn't enough. An old backup of the data directory still
     has the old key file, which still opens the old master key. After the
     rotation, it opens nothing new.
   - Files aren't encrypted again. A backup taken before the change is only
     as safe as the old level was.
5. **People changing works the same way.** A new administrator, service
   account or user gets a way in when the level says so. One who is
   removed, or is no longer an administrator, causes a rotation. Private
   volumes already do this when a holder leaves (ADR-0045).
   - The last administrator who can unlock TritonDrive can't be removed or
     made a plain user while the level needs one.
   - The only Tang server can't be removed at *Your network*.
6. **A change that would leave too few ways in is refused.** TritonDrive
   keeps the old level and says why, in these words:
   - *no administrator has a password yet*
   - *save a recovery key first* (levels 2 and 3), *save two recovery keys
     first* (level 4)
   - *add a Tang server first* (level 2)
   - *TD_KEK in the Docker settings unlocks it by itself; remove TD_KEK
     first*
7. **On a new machine,** the old machine's level isn't used. You import
   with a recovery key or passphrase, as now, and the new machine keeps its
   own level.
   - If the old machine used another level, not *Automatic*,
     administrators see it at the top of every page until one of them
     chooses: switch to it, with their password as for any change, or keep
     the new machine's.
   - Nothing is shown when `TD_SECURITY_LEVEL` sets the new machine's
     level, or when the two are at the same level, whatever their
     options.
   - A master key replacement the old machine still had to do doesn't come
     with the pool either.
8. **A lost key file at Automatic** no longer stops the start. TritonDrive
   starts locked. A recovery key or passphrase unlocks it. Then it makes a
   new key file and replaces the master key, as the old file may be in
   someone else's hands.

### Recovery keys at the higher levels

- At levels 2, 3 and 4, losing every way in means losing the data.
- So those levels are refused until there is a recovery key or
  passphrase: two at level 4.
- The web app's setup makes them before it sets the level, and asks you to
  tick that you saved them. At level 4 it makes two, and asks you to keep
  them in different places.

## What the web app says

Short sentences. No technical words the person setting it up doesn't
need. A four-step meter shows each level's security.

### Setup: choosing a level

**How should TritonDrive unlock after a restart?**

Everything TritonDrive stores is encrypted. After a restart it stays locked
until something unlocks it. Pick what suits where this machine lives. You
can change it later.

| Choice | Meter | Says | Good for |
|---|---|---|---|
| **Automatic** | 1 of 4 | Unlocks by itself. Anyone who takes this machine can read your files. | A machine in a locked room, or with its disks already encrypted. |
| **Your network** | 2 of 4 | Unlocks by itself while it can reach your Tang server. Taken away, it stays locked. | Restarts with nobody around. Needs a Tang server. |
| **Administrator** (recommended) | 3 of 4 | Waits for an administrator to sign in. Taken away, it stays locked. | Most setups. |
| **Recovery key only** | 4 of 4 | Waits for a recovery key or passphrase. Taken away, it stays locked, even if someone knows a password. | Shared or exposed machines. |

For *Your network* and *Administrator*, two checkboxes:

- **Service accounts can unlock it.** Apps like Kubernetes can unlock it
  after a restart. Anyone with a service account's token and a copy of the
  disk could read everything.
- **Any user can unlock it.** Not only administrators. Anyone with a user's
  password and a copy of the disk could read everything.

### Setup: saving a recovery key

**Save your recovery key**

If nothing else can unlock TritonDrive, this key can. Without it, your
files are gone for good.

*[the key, in full]* · Copy · Download

☐ I've saved it somewhere safe, away from this machine. · **Continue**

At *Recovery key only*: **Save two recovery keys.** If nothing else can
unlock TritonDrive, these keys can. Keep them in different places. Without
them, your files are gone for good. ☐ I've saved both, in different
places, away from this machine.

### Setup: adding the Tang server (Your network)

**Add your Tang server**

TritonDrive unlocks by itself while it can reach this server.

Address · **Check** · *its signing key, to compare with `tang-show-keys`* ·
**It matches: add it**

### The locked page

**TritonDrive is locked**

- *Administrator:* It restarted. An administrator needs to sign in to
  unlock it.
- *Your network:* It can't reach your Tang server. An administrator can
  sign in to unlock it.
- *Recovery key only:* Enter a recovery key or passphrase to unlock it.
- *Automatic, its key file lost:* It can't find its key file. Enter a
  recovery key or passphrase to unlock it.
- Under the sign-in form: *Use a recovery key instead.* Under the recovery
  key form: *Sign in instead.*
- Unlocked, but the pool didn't open: *Unlocked, but the storage pool
  didn't open yet.* and why. TritonDrive tries again every few seconds.

### Settings: Security level

**Security level** · *How TritonDrive unlocks after a restart.*

*Administrator* · meter · 3 of 4

Waits for an administrator to sign in. Taken away, it stays locked. *(With
an option on:)* Service accounts can unlock it too. · **Change**

Set in the Docker settings: *Set by TD_SECURITY_LEVEL in the Docker
settings. Change it there.*

Waiting: **Waiting to switch to Your network.** Add a Tang server first.

### Changing it

- **Raise to Recovery key only?** After this, only a recovery key or
  passphrase unlocks TritonDrive after a restart. TritonDrive will replace
  its master key, so the old ways in stop working. It takes a few seconds.
  · Your password · **Raise level**
- **Lower to Automatic?** After this, TritonDrive unlocks by itself. Anyone
  who takes this machine can read your files. · Your password · **Lower
  level**
- **Change who can unlock it?** Any user can unlock it too. Service
  accounts can't unlock it any more. TritonDrive will replace its master
  key, so the old ways in stop working. It takes a few seconds.
- **Refused:** *Can't switch to Your network: add a Tang server first.*
- **Refused, last administrator:** *admin is the last administrator who can
  unlock TritonDrive. Give another administrator a password first, or
  change the security level.*

### After an import

At the top of every page, for administrators:

**Your old machine used Administrator.** This machine unlocks by itself
until you choose. · **Switch to Administrator** · **Keep Automatic**

When the new machine isn't at *Automatic*: *This machine uses Your
network.* **Switch** opens *Changing it* with the old level and its options
picked.

## What the docs say

The operations guide gets a section for people who set TritonDrive up with
Docker: the four levels, in the words above, the variables in the table
above, and an example.

```yaml
services:
  tritondrive:
    environment:
      TD_SECURITY_LEVEL: network
      TD_TANG: http://tang.lan#<thumbprint>
      TD_UNLOCK_ALSO: services
```

## Consequences

- **New setups wait for someone after a restart** by default. Only
  *Automatic* and *Your network* restart with nobody there.
- **Existing data directories with a key file stay Automatic** until
  someone changes the level.
- **A level is enforced by which ways in exist,** not by a setting that
  TritonDrive trusts.
- **Raising the level protects from then on.** Backups taken before are
  only as safe as the old level.
- **Not done:**
  - A *Lock now* button, and locking after a time with no use. While
    TritonDrive runs, its keys are in memory.
  - Needing two secrets to unlock (Shamir's secret sharing, as clevis
    `sss` does).
  - A TPM.
- **Tests:**
  - The slots: each level refused while it would leave too few ways in;
    after a restart each way in unlocks and nothing else does; the pool's
    copy holds only recovery keys and passphrases, and an import ignores a
    slot slipped into it; a table edited without the keys refused; `TD_KEK`
    only at Automatic; a lost key file (`keys.TestKeeperLevels`,
    `TestKeeperLevelTampered`, `TestKeeperLevelWithTDKEK`,
    `TestKeeperLostKeyFile`).
  - The server: Administrator, Recovery key only and Your network (a test
    Tang server), each with a restart and the ways that unlock it; the
    Docker settings winning, with a pinned Tang server; people added and
    removed, the last administrator kept; NFS and SMB while locked; the
    variables and the log line (`server.TestSecurityAdmin`,
    `TestSecurityRecovery`, `TestSecurityNetwork`, `TestSecurityEnv`,
    `TestSecurityPeople`, `TestSecurityLockedProtocols`,
    `TestParseSecurity`, `TestLockedHow`; `httpapi.TestSecurityRoutes`;
    the daemon's `TestOptions`, `TestKeys`).
  - An import: the new machine keeps its own level, at *Automatic* or
    *Administrator*; the old one is shown unless it was *Automatic*, the
    same level (with other options here), or `TD_SECURITY_LEVEL` sets the
    new one's; keeping or switching
    ends it; the old machine's wish for a new master key stays behind
    (`server.TestImportKeepsOwnLevel`).
  - The web app: setup at each level, the locked page, Settings and its
    changes, the warning after an import (`security.test.tsx`,
    `App.test.tsx`).
  - The bench: see [Measured](#measured).

## What changed while building it

- Setup through the API records no level, so it stays *Automatic*. The web
  app's setup picks *Administrator*. The proposal had `admin` as the
  default for every new setup.
- While locked, every NFS client a share lets in waits, not only those of
  shares set to wait. Nothing could be served anyway.
- The web API answers `503` (`node_locked`) while locked, as for any
  service not ready yet.
- Lowering to *Automatic* drops the other ways in on this machine without
  replacing the master key. The key file is the weakest way in, and opens
  everything by itself.
- A lost key file at *Automatic* starts TritonDrive locked, instead of
  stopping the start.
- *Your network* is refused until a Tang server is added, not until one
  answers: one that is down still unlocks it once it is back.
- The last administrator who can unlock it, and the only Tang server at
  *Your network*, can't be removed.
- An import copied the old machine's level, but only into a machine that
  had none recorded: one set up through the API. One set up in the web
  app kept its own, without a word. Now a new machine always keeps its
  own, and administrators are shown the old one to choose (rule 7).

## Measured

The bench's recovery suite, `20261205-031340-recovery`: 5 of 5 passed.

- Raising a node set up through the API from Automatic to *Your network*
  took 0.88 s, the master key replaced with it (10 file keys wrapped
  again, 10 secrets sealed again). The key slots then: an administrator's,
  the recovery key's and the Tang server's. No key file.
- Killed and started again, TritonDrive was unlocked through Tang by the
  time it first answered, 5.7 s after the kill with the container's own
  start. NFS 4.2 read all 10 files.
- With the Tang server stopped, killed and started again: still locked 30 s
  on, and the API answered `503 node_locked`. An NFS 4.2 read started then
  was still waiting 20 s later. The administrator's sign-in unlocked it,
  and the read finished 6.4 s after it with all 10 files right: the gap is
  the client's own wait between tries.
- Lowered to *Automatic* in 0.08 s, with no new master key. The key slots:
  this machine's and the recovery key's. Killed and started again, it
  unlocked by itself, and NFS 4.2 read all 10 files.
- A new machine (rule 7): the old one raised to *Administrator* in
  1.49 s, its master key replaced, then its data volume destroyed. Set up
  again through the API, the new machine imported the pool in 1.16 s. It
  stayed at *Automatic* and showed the old machine's *Administrator* to
  choose. Every file the snapshots saw read back right, 322 of them, and
  *Keep* ended the choice.
- The other recovery scenarios passed as before. Tang opened a private
  volume 5.7 s after a restart, as in the run before levels.
