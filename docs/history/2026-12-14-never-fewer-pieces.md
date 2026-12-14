# 2026-12-14 — A block is stored whole, or not at all

Protection comes first: a block written under Parity must survive losing
any one account, from the moment the write is acknowledged. That did not
always hold.

## What happened

The write quorum is every shard, but two decisions lowered it:

- An account resting for its daily upload limit (ADR-0037), or one that
  refused its credentials, was left out of placement. With no other
  failure domain, the block was stored without that shard, down to the
  shards needed to read it.
- A shard refused for rate with no spare left (ADR-0041) was treated the
  same way.

With Parity over three accounts that is two pieces of three: readable, with
no protection left. Losing a second account before repair would lose those
blocks, though the copy that wrote them finished without an error. The
only sign was "some data has fewer copies" an hour later.

## What changed

- `redundancy`: `storeAs` stores the profile's write quorum or fails
  (ADR-0065). With too few failure domains taking shards it fails before
  uploading anything, and the error names the accounts and why. A rate
  refusal with nowhere else to go waits for the account's first rest,
  within 45 s of the write's start (`writeRateBudget`), asks again on any
  free domain, and fails if still short. Packs, repacking and protection
  changes go through the same path and retry later. A profile with its
  own `MinWrite` is unchanged.
- `ProfileStatus` gives `WriteQuorum` and `Taking`, the failure domains
  that take shards now.
- `server`: the pool status lists `blocked` profiles that a volume uses,
  with the volumes; health is "attention". A `saving-blocked` warning goes
  out after 10 minutes ("New files can't be saved to volume v"), with
  "Fixed:" when it ends, and it holds back task alerts meanwhile, as an
  account's trouble does.
- The web app: a banner on *Storage pool* for each blocked protection, the
  health title, and every text that promised "new data goes to the other
  accounts" now says "if there are enough of them". The help texts on
  *Space* and in an account's limits no longer say a block is stored
  without a piece.
- ADR-0065; status notes on ADR-0037, ADR-0041 and ADR-0050; `layer1.md`
  (daily limits), `layer4.md` (L4-R3), AGENTS.md, the operations guide
  (*When too few accounts take uploads*, the alert lists, the JSON
  format), coverage POOL-80 and the alert note, and PLAN.md's storm
  finding.

## Tests

- Rewritten: `TestDailyUploadLimitRestsABackend`,
  `TestRefusedForRateWithNowhereElse` (with a test clock: one 30 s wait,
  then whole; a second refusal fails), `TestRefusedCredentials`.
- Extended: `server.TestAlertRefusedAccount` (blocked profile, health,
  the warning after 10 minutes, its fix, a write after). Its last write
  was cut to 200 bytes: 1 MiB in this fixture's tiny blocks took a minute
  under the race detector.
- New web test: "says which volumes can't take new files while too few
  accounts take uploads".
- gofmt and vet are clean. Every Go package except the FUSE, SMB and NFS
  adapters (they need `/dev/fuse`; CI's `shares` job runs them) passes with
  the race detector, and the changed tests three times in a row. The web
  type check and its 245 tests pass.

## Left for the bench

The bench's pools have spare accounts, so the daily-limit scenarios keep
writing as before. `TestLossThrottlingStorm` is the one to watch: its two
disks are never throttled, but all six cloud accounts can rest at once.
Such a write used to store a block short; now it waits up to about 30 s
for the first rest to end, and fails only if none ends within 45 s.
