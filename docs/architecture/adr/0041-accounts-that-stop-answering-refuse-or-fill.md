# ADR-0041: Accounts that stop answering, refuse or fill up

**Status:** Accepted — 2026-12-02. Amends Layer 1's retries (R9) and
placement (R8): a request that moves nothing for 20 s fails as no answer
and is not retried, refused credentials keep an account out of placement
until a request to it succeeds, and the cool-down after transient failures
doubles with each in a row; ADR-0037: a shard refused for rate with no
other account to go to is left for repair, as a resting account's is,
instead of failing the write; Layer 1's reads: a block that only accounts
refusing for rate keep from being read is asked for again, for up to 30 s,
instead of failing its reader; and the pool page (L4-R3): an account's card
says it is full, refuses its credentials, or does not answer, since when.
Amended by ADR-0065: a shard refused for rate with nowhere else to go is
no longer left for repair; the write waits for the account's first rest,
up to 45 s, asks again, and fails if it still has nowhere to go. A
refusing account's shard no longer goes missing either.

## Context

The end-to-end bench's losses suite (PLAN.md, phase 4) found four ways an
account fails that TritonDrive handled badly: three it rode out but did not
show, one of them slowly, and one that failed writes:

- **An account stops answering.** With s3-2 taking requests and sending
  nothing back, 40 files of 1 MiB took 301 s to write, against 0.45 s with
  every account up; the slowest took a minute each. A request waited
  minio-go's minute for an answer's headers, then failed as unavailable,
  and the shard went to a spare account. The health cool-down, 30 s, ended
  before the next wait did, so placement chose s3-2 again and again; and
  once the writes stopped, nothing asked it, and the pool page said
  healthy. The Drive driver had no limit at all: it used Go's default
  client, which waits as long as the caller does.
- **An account fills up.** Layer 1 marked s3-3 full when it refused a write
  for space, and the pool's health said attention, but no account said
  which: the API's account had no field for it, and the page said "An
  account in the pool is unreachable or full".
- **An account's credentials are revoked.** S3's `InvalidAccessKeyId` and
  Google's refused token mapped to no error kind. Health counted only
  transient errors, so a refusing account stayed healthy: placement kept
  choosing it, each shard failed and went to a spare, and the pool page
  said healthy for five minutes, until the scenario gave up.
- **An account refuses for rate, and no other can take the shard.** With
  half of every account's requests throttled, 1 to 3 of 40 writes got an
  error in 2 of 6 runs. A shard refused for rate through its four tries
  makes its account rest (ADR-0037); with other accounts resting too, no
  spare was left, and the write failed, though the shards stored were
  enough to read the block. ADR-0037 already stores a block without a
  resting account's shard, and repairs it when the rest ends.
- **Accounts refuse reads for rate.** With the writes fixed, the same storm
  failed the reads in 2 of 4 runs: 1 of 322 files was cut short, never
  wrong. drive-2 refused 73% of its reads' requests. A block's read asked
  each shard four times over a few seconds, and with two of
  its three shards refused all four times it failed, though every shard was
  there and the next try might well have been answered.

## Decision

- **A request that moves nothing for 20 s fails as no answer.** The HTTP
  drivers -- S3 and Google Drive, its token endpoint included -- send their
  requests through `backend.Watch`, which cancels a request once nothing
  has moved, either way, for `backend.NoAnswerAfter` (20 s): none of its
  body taken to send, no answer, none of the answer's body read. A provider
  that stops reading an upload fills the connection's buffers, so the body
  stops being taken; one that took it and does not answer sends nothing.
  It fails with `backend.ErrNoAnswer`, a kind of `ErrUnavailable`. A slow
  upload or download that keeps moving never fails for it, however long it
  takes: what counts is bytes moving, not a request's length.
  - This replaces a first try that gave each request a deadline of 20 s
    and a second for every 256 KiB it moved. Over a slow uplink shared by a
    dozen uploads at once -- the cache flushes four blocks, each its shards
    in parallel -- healthy accounts would have missed it.
- **No answer is not retried.** `WithRetry` returns `ErrNoAnswer` at once:
  Layer 1 puts the shard on another account, or reads other shards,
  instead of waiting on the same provider again.
- **Refused credentials are their own kind.** `backend.ErrCredentials`:
  S3's `InvalidAccessKeyId`, `SignatureDoesNotMatch`, `AccessDenied`,
  `ExpiredToken` and `InvalidToken`; Google's token endpoint refusing the
  account (any 4xx but 429, which is throttling) and Drive's 401. It is not
  transient: nothing retries it.
- **Health remembers each run of failures** (`redundancy.health`):
  - A transient failure, no answer among them, makes an account unhealthy
    for a cool-down that doubles with each failure in a row -- 30 s, 1, 2,
    4, then 8 minutes at most. Unhealthy accounts are still tried after
    healthy ones; they may hold the only copy left.
  - Refused credentials make it unhealthy until a request to it succeeds,
    however long: the usage refresh every five minutes, or an account
    refresh from the web app, once it is signed in again or its key fixed.
    Placement leaves it out meanwhile, as it does a resting account
    (ADR-0037), and reads ask it last, so the refresh asks an unhealthy
    account that reports no usage, as S3 does, for the pool's superblock;
    any answer, the superblock found or not, ends the refusal.
  - Any success ends both. `Status` gives each backend's `Problem`: its
    kind (refused or unreachable), the run's first failure, the latest,
    and what it said.
- **A shard refused for rate with nowhere else to go is left for repair**
  (amending ADR-0037). Its account rests from that refusal on, so the shard
  counts as a resting account's: the write succeeds if what is stored is
  enough to read the block, the block counts as degraded, and the shard is
  written when the rest ends (`WakeRested`). A shard that fails otherwise --
  an account down, out of space -- still holds the profile's quorum, as
  before.
- **A read held up only by refusals for rate waits for them.** When a
  whole-block read has too few shards, and the shards refused for rate
  would make up the rest, it waits and asks for those shards again: about
  a second, then two, four and eight at most, each drawn down by up to half
  so reads refused together do not all ask again together, or as long as
  the provider asked if longer. It starts no wait that would end more than
  30 s after the read began, then fails as unavailable. A read short for
  any other reason -- an account down, a shard lost -- fails at once, as
  before. A range read falls back to a whole-block read when a fetch fails,
  so it waits the same way, and so do migrations and compaction.
  `Stats.ThrottledReads` (`pool_events_total{event="throttled_read"}`)
  counts the reads that waited.
  - More tries in `WithRetry` were the other way. They would hold up writes
    too, which go to a spare account instead, and every caller of a
    backend, where only a block that cannot be read otherwise needs them.
- **The pool page says which account, and what.** An account gains `full`
  and `problem` (kind, since, message). Its card and its row on the pool
  page show "Sign-in refused" (Drive), "Key refused" (S3), "Unreachable"
  or "Full", and the card says what TritonDrive does meanwhile and what to
  check; the pool's banner names the accounts that need attention.

## Consequences

- A provider that stops answering costs a write one 20 s wait, then its
  shards go elsewhere until the cool-down ends; the pool page says so at
  once (the bench's figures: `docs/history/2026-12-02-losses.md`).
- An account that stops answering, with nothing asking it, counts as
  unreachable until its cool-down ends, then as healthy until a request to
  it fails again.
- An account back after a run of failures is asked again only when its
  cool-down ends, up to 8 minutes on, or at the next usage refresh: on the
  bench, `s3-2` back after its writes failed counted as unreachable for 4
  minutes more, where the 30 s cool-down took half a minute. Its shards
  are read last meanwhile, and new ones go elsewhere.
- In a throttling storm, writes go on with blocks a shard short, repaired
  as the accounts' rests end; a profile with no parity still fails a write
  whose only copy is refused.
- In a throttling storm, a read whose block needs a refused shard takes
  seconds where it took milliseconds: its client waits, up to about 30 s
  and one more round of tries, where it got an error before. That is under
  the minute after which NFS clients report a server not responding. A
  storm that refuses a shard for longer still fails the read.
- A provider that answers after 20 s of silence -- a slow server-side copy,
  say -- fails as no answer. TritonDrive's requests move a shard or a pack
  of a few MiB at most, which no provider should take that long to answer.
- Signing a Drive account in the pool in again was not possible: a Google
  sign-in under the name of an account in use was refused, and with Google
  a revoked grant's refresh token stays revoked, so a revoked account stayed
  refused; the bench, whose Google took the token back once the revocation
  was lifted, refreshed the account instead. ADR-0042 signs a Drive account
  in again, and gives an S3 account its new key; the bench's Google now
  keeps a revocation, as Google does.
- Tests: `backend.TestWatchNoAnswer`, `TestWatchNoAnswerWhileConnecting`
  (a transport that drops the cancellation's cause, as dialling does),
  `TestWatchBodyStops`, `TestWatchUploadNotTaken` and
  `TestWatchSlowButMoving` (requests and answers trickling for several
  times the idle time succeed), `TestWatchCallerCancels`,
  `TestRetryLeavesNoAnswerToTheCaller`; each
  driver's `TestNoAnswer` (S3: a write and a read; Drive: the token
  endpoint, a write, a lookup and a read) and `TestErrorMapping`;
  `redundancy.TestHungBackendLeftBehind` (one wait, then 20 writes and 10
  reads without asking it), `TestRefusedCredentials` (three backends,
  three shards a block: after the first write fails on the refusal, none
  tried on it, each block stored without that shard; healthy again after a
  usage refresh), `TestRefusedForRateWithNowhereElse` (a shard refused for
  rate left for repair and written when the rest ends; two of three
  refused, or an account down, the write still fails),
  `TestThrottledReadWaits` (two shards refused twice, the block read after
  two waits; the provider's hint honoured; a shard refused with another
  account down waited for; two accounts down, or one refused and two down,
  failing at once; refused throughout, failing after 22 to 30 s of waits),
  `TestRefusedCredentialsWithoutUsage` (the refresh's lookup, refused and
  then answered; a healthy account not asked) and
  `TestHealthCoolingDoubles`; the web app's account and pool tests.
  Without the watchdog in either driver, with answers' or uploads' bytes
  not counted as moving, with a dropped cause not taken for no answer, with
  no answer retried or mapped as a network error, with refusals ignored or
  refused backends placed, with a cool-down that does not double, without
  the refresh's lookup, with a shard refused for rate failing the write,
  with any missing shard counted as resting, with a throttled read not
  waiting, waiting for any transient failure or when the refused shards
  could not make up the block, waiting without end, ignoring the
  provider's hint or not waiting longer each time, one of them fails. The
  bench's `TestLossAccountDownDuringUploads`, `TestLossAccountFull` and
  both `TestLoss…CredentialsRevoked` check the pool page and the time a
  write takes, and `TestLossThrottlingStorm` that no client sees an error.
