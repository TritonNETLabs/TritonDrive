# 2026-11-30 — Every account in the pool has a size

ADR-0038. The pool counted an account that reports no size as unlimited.
S3 never reports one, and neither does a Google account with unlimited
storage. With enough of them the pool's room was unlimited and rebalancing
showed it could add *Nothing*, without saying why. The size an
administrator could set was optional, and empty meant unlimited.

## What was built

- **The rule** (`server/accounts.go`, `server/pool.go`). An account in the
  pool has a size: the provider reports it, or it has the most the pool
  may store in it, the quota that already existed.
  - Adding an S3 account without a size is refused, before the endpoint is
    reached. So is adding any other account that reports none, after the
    probe.
  - A Google account is the exception: it is added after its sign-in all
    the same, and marked `needs_size`.
  - Creating, importing or adding to a pool refuses an account that needs
    a size. Nor can the size of one that reports none be cleared.
  - Providers say whether they report sizes (`reports_size`): Google Drive
    and folders do; S3 does not.
- **The web app**.
  - Adding an account asks *All the space the account has free* or *Up to
    a size* for Drive and folders, and requires a size for S3.
  - Drive's choice warns that a Google Workspace account reports its
    organisation's storage.
  - After a Google sign-in that reports no limit, the account's *Limits*
    dialog opens at once, asking for its size. The same choice is in
    *Limits* later.
  - Cards say *Pool may store: All it has free*, a size, or *Not set*, with
    a warning and a *Set a size* button.
  - The new-pool form leaves an account with no size unticked and greyed
    out. *Add to the pool* becomes a link to set its size.
  - The Space card names members with no size, and says why rebalancing
    can add nothing.
- **The bench**.
  - Topologies take a `size` for each account, which the runner passes when
    it adds the account. The smoke and speed topologies give their S3 and
    Drive accounts 1 TiB each. In speed, every account gets the same size,
    so data spreads across them as evenly as when all were unlimited.
  - New scenario `TestSmokeAccountsHaveASize`.

## Checks

- Go:
  - New tests `TestAccountsNeedASize` and `TestGoogleAccountWithNoLimit`.
  - The fake Google leaves out the limit of unlimited storage, as Google
    does.
  - Tests that added a size-less memory account now give it a size.
- Web app: seven new tests, covering the S3 size, the Google account asked
  for its size, the card's warning, going back to all the free space, the
  new-pool form, the pool's add link and the Space card.
- `make check`, the web app's 137 tests and its build, and smoke 15 of 15.
- The pool suite passed its other three scenarios every time.
  `TestPoolRebalanceAfterAddingAnAccount` failed in 2 of 8 runs.
  - Both failures were full-suite runs on this change. The run moved 506 of
    the estimate's 507 shards and ended `stuck`.
  - It passed alone on this change 2 of 2, and on the commit before 3 of 3,
    each time moving 1,014.1 MiB against an estimate of 1,013.8 MiB.
  - Nothing here runs differently for the suite's accounts, which all
    report their size. Writes go in parallel, so where blocks land varies
    from run to run.
  - The cause was in rebalancing, and is fixed: see "The last shard" in
    `2026-11-30-rebalancing.md`.
