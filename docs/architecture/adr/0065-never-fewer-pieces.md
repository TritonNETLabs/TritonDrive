# ADR-0065: A block is stored with all its pieces, or not at all

**Status:** Accepted — 2026-12-14. Amends ADR-0037 (a stripe with no other
failure domain is no longer stored without a resting account's shard) and
ADR-0041 (a shard refused for rate with nowhere else to go no longer
leaves the block short: the write waits for the rest, then fails). Amended
by ADR-0066: while changes go up as they are made, a write also needs as
many accounts taking uploads as each batch goes to.

## Context

A profile's write quorum is every shard unless the profile sets
`MinWrite`, and none of the daemon's profiles does: Parity writes three
shards to three accounts, so that any one can be lost. Two decisions let
writes through with fewer:

- ADR-0037: when an account rests for its daily upload limit, a block with
  no other failure domain to go to is stored without that shard, "never
  below the shards needed to read it", and repaired when the rest ends.
  For a day, at Google's 750 GiB.
- ADR-0041: a shard refused for rate, with no spare left, counts as a
  resting account's: the same. So does a shard for an account whose
  credentials were refused, as placement leaves it out.

With Parity over three accounts, that is two shards of three: readable,
but with no protection at all. Losing one more account meanwhile loses
those blocks, though the copy that wrote them finished without a word, and
no alert said so until repair had failed for an hour. The reason given was
availability: writes stall otherwise. ADR-0037 also turned down keeping the
block on the node instead, as one copy on one disk.

People who choose Parity chose to survive losing an account. They should
get that for every block, or be told the write did not happen.

## Decision

**A block is stored with its profile's write quorum, or the write fails.**
Rests and refused credentials no longer lower it. This holds wherever a
block is stored: a file's blocks, packs of small blocks, repacking, and a
volume's protection change (`storeAs`). A profile's own `MinWrite`, a
choice made when it is defined, still stands.

- **Spares first, as before.** Placement leaves out resting, refusing and
  full accounts, and a shard whose account fails goes to the next failure
  domain the block's other shards leave free. With more accounts than
  shards, a resting account changes nothing.
- **Refused for rate, nowhere else to go: wait once.** The account rests
  from the refusal on, 30 seconds the first time (ADR-0041). The write
  waits for that rest to end and asks for the missing shards again, on any
  domain the stored shards leave free. It starts no wait that would end
  more than `writeRateBudget`, 45 seconds, after the write began: enough
  for one rest and the retries before it. A second refusal in a row rests
  the account a minute, and the write fails. Reads already wait about as
  long for refusals (ADR-0041).
- **Resting for the day, credentials refused, not answering: fail.** None
  ends in seconds.
- **Nothing is uploaded for a write bound to fail.** When fewer failure
  domains take shards than the block needs, the write fails before sending
  any: no account's daily limit is spent on shards that would be deleted.
  The error names the accounts and why: `drive-3 rests until
  2026-12-15T00:00:00Z (daily-limit)`, `drive-2 refuses its credentials`.
- **The client keeps its data.** A failed write is an error to the client
  (EIO through FUSE), as when an account is down today. Background work
  that hits it retries later: packs of small files stay journalled in the
  cache (ADR-0022), a protection change pauses as "unreachable" and tries
  again, repacking runs the next hour.
- **Said where people look.**
  - Layer 1's profile status gives each profile's `WriteQuorum` and how
    many failure domains take shards now (`Taking`): not resting,
    refusing credentials, failing, draining or full.
  - The pool status lists `blocked` profiles: those a volume uses with
    fewer taking shards than they need, with the volumes. The pool's
    health is then "attention".
  - The pool page shows a banner for each: "New files can't be saved to
    volumes files, photos." with how many accounts it needs and how many
    take uploads.
  - A warning alert, `saving-blocked`, once it has lasted 10 minutes: "New
    files can't be saved to volume v", fixed when enough accounts take
    uploads again. While it lasts, failing tasks are its doing, as with an
    account's trouble (ADR-0050).
  - Texts that promised "new data goes to the other accounts" now say "if
    there are enough of them".

## Consequences

- No block is ever stored with less protection than its volume's profile
  because an account rests, refuses or fails. "Some data has fewer copies"
  now comes only from losing data already stored, and repair.
- With exactly as many accounts as a profile's shards -- Parity on three
  -- one resting, signed-out or silent account stops new files to those
  volumes until it is back: for a daily limit, until midnight UTC. Copies
  fail rather than finish unprotected. The way out is one account more
  than the profile needs, which the alert and the banner say.
- A write can take up to about 45 seconds longer when an account refuses
  for rate and no other can take its shard, instead of finishing short.
- `WakeRested` still queues degraded blocks when an account takes shards
  again: repairs leave resting accounts out, so a block that lost a shard
  meanwhile may wait for one.
- `DegradedWrites` counts only writes under a profile with a lower
  `MinWrite`.

## Tests

`redundancy.TestDailyUploadLimitRestsABackend` (no spare: refused, saying
why, nothing uploaded, `Taking` 2 of 3; every shard once the limit rises; a
mirror refuses with a copy resting; a spare takes it),
`TestRefusedForRateWithNowhereElse` (one 30 s wait, then every shard; a
second refusal fails the write and leaves no placement; an account down
fails at once, without waiting), `TestRefusedCredentials` (writes refused,
saying why, asking no account; every shard once signed in again);
`server.TestAlertRefusedAccount` (the pool's `blocked` and health, the
warning after 10 minutes, its fix, a write once the account is back); the
web app's "says which volumes can't take new files" test. The bench's
scenarios with spare accounts (`TestSmokeDailyUploadCap`,
`TestSmokeDailyUploadLimit`, `TestLossThrottlingStorm`) keep writing
throughout, as before.
