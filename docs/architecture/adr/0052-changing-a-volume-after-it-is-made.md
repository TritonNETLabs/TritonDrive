# ADR-0052: Changing a volume after it's made

**Status:** Accepted — 2026-12-06. Builds on ADR-0013 (released blocks and
their grace), ADR-0022 (packs), ADR-0028 (locks across protocols), ADR-0030
(locks kept across restarts), ADR-0037 (daily limits and rebalancing),
ADR-0045 (private volumes) and ADR-0050 (alerts). Changes Layer 1's
migration (L1-R10), Layer 3's volumes (L3-R1) and Layer 4's volume routes.

## The problem

A volume's protection, its name and whether it is private were fixed when
it was made.

- To give a volume more protection -- a second account bought, a single
  copy now holding files that matter -- an administrator had to make a new
  volume, copy every file into it, and move the shares.
- A volume named in a hurry kept its name.
- To make a volume private, its files had to be copied into a new private
  volume.

Layer 1 had `Migrate`, which stores one block again under another profile.
Nothing called it. It also deleted the block's old copies at once, so the
pool's newest metadata snapshot -- up to a snapshot interval old -- could
name copies that were gone.

## The decision

### Change protection

*Change protection* on the volume card lists the same choices as *Create
volume*, each with how many account losses it survives. Choices the pool
can't provide are greyed out. It is `PATCH /api/volumes/{name}` with
`profile`.

- **New files get the new protection at once**, in volumes already open
  too.
- **The files already there move in the background**: every block the
  volume uses, its snapshots' too, is stored again under the new profile.
  A block of its own is re-encoded. Small files packed together (ADR-0022)
  move into new packs of the new profile; a pack all of whose pieces move
  is re-encoded whole. Packs mix volumes of the same profile, so a pack
  keeps the pieces of other volumes.
- **Old copies wait out the grace.** Each block's old copies become
  *former shards*, recorded beside the placements. The sweeper leaves them.
  The hourly compaction deletes those older than the grace, which is that
  of released blocks: an hour, or three snapshot intervals if that is
  longer. Until then they count as stored on their accounts.
- **So it needs room for the whole volume at the new protection** while it
  runs. The dialog shows the room needed -- the volume's size -- and the
  room the pool has at the new protection, and the change is refused
  without it (`507 no_space`).
- **Less protection warns**: "If an account is lost, files in this volume
  can be lost."
- **It is upkeep** (ADR-0037). It moves within each account's share of its
  daily limits, and pauses until the next UTC day when one runs out.
  Raising a limit lets it go on at once.
- **It survives a restart.** A record of it is kept in the system database
  until a pass over the volume finds nothing left to move. Blocks still in
  the cache under the old profile are uploaded first.
- **A locked private volume can change too.** Which blocks a file uses is
  not secret.
- **The card shows the move**: "Moving to Mirror: 2.1 of 5.3 GB", with a
  bar. While it waits it says why: the daily limits (until when), an
  account not answering, no room, or another problem. It tries again every
  ten minutes. A stop for a problem that lasts half an hour sends an alert
  (ADR-0050). Until the move ends, the card counts the account losses the
  less protected of the two survives.
- **Cancel = choose the old protection again.** What has moved moves back;
  only that needs room.

### Rename

*Rename* on the volume card, or `PATCH /api/volumes/{name}` with `name`.
The name follows the rules for a new volume.

- **Shares keep working** over every protocol, and Kubernetes volumes too:
  clients go by share names, never volume names. NFS file handles hold a
  share's id and a file's.
- **What names the volume follows it**: its shares, its private key's
  copies, a key change or protection change under way, the Tang servers
  that open it, and the locks WebDAV and NFS keep across restarts. A kept
  lock's record names its volume in a `volume` member, which the rename
  rewrites. In memory, protocols keep locks by the volume's id, which never
  changes.
- **A note is saved first**, so a restart in the middle finishes the
  rename.
- **A private volume's key copies are sealed to its name**, so it is sealed
  again under the new name before the rename. That needs the key: a locked
  private volume must be opened first ("Open it first, then rename it").
- A rename while the volume's key is changing is refused, with "try again
  in a minute".

### Make private

*Make private* on a normal volume's card, or `POST
/api/volumes/{name}/private`. It asks to confirm.

- The volume gets a key of its own, sealed for the people a new private
  volume's key is (ADR-0045): its share users, administrators with a
  password, and the node's recovery keys and passphrases. New files' keys
  are wrapped by it at once.
- In the background every file key it has, snapshots' too, is wrapped
  again by the volume's key -- metadata only; no data is uploaded again --
  and fresh metadata snapshots replace those holding them wrapped by the
  master key. This is a key change of ADR-0045: after a restart it goes on
  when the volume is next open.
- **The limit, stated plainly in the dialog**: someone with this node's
  recovery key and an old copy of its records can still read the files in
  it now, until those files change. To avoid that, make a new private
  volume and copy the files in instead.
- A private volume stays private.

### The API

| Route | Does |
| --- | --- |
| `PATCH /api/volumes/{name}` | Also takes `profile` and `name`. The name changes last. |
| `POST /api/volumes/{name}/private` | Makes a volume private; answers the volume |
| `GET /api/volumes` | A volume moving has `moving`: `from`, `to`, `started`, `done` and `total` (bytes; `total` is 0 until it has looked), and while it waits `paused` (`limits`, `unreachable`, `space`, `error`), `paused_until` and `error` |

## Left out

- Making a private volume normal again.
- Protection for one folder only.
- Moving files between volumes.

## Consequences

- `Migrate` no longer deletes the old copies: the pool holds both for the
  grace. The placement summary counts them (`FormerShards`, `FormerBytes`)
  and each account's used space includes them; Status counts
  `BlocksMigrated` and `FormerPurged`.
- A pool that restores an older metadata snapshot finds the blocks it
  names: either the new copies, or the old ones still there.
- Moving a volume uploads it again, at least once, at its new size. On
  accounts with daily limits a large volume takes days.
- Lock records saved before this change are re-keyed as they are restored.
