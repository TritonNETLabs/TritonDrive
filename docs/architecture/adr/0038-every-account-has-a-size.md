# ADR-0038: Every account in the pool has a size

**Status:** Accepted — 2026-11-30. Amends ADR-0014: an account that reports
no size, S3 among them, is added with one.

## Context

Layer 1 counts an account's room from what the provider reports and the
operator's quota for it, and counts an account with neither as unlimited
(R8). S3 reports nothing: the S3 API cannot say how much a bucket may hold
(MinIO's bucket quotas and Backblaze's caps are outside it). Google Drive
reports an account's storage, but leaves the limit out for an account with
unlimited storage. A Google Workspace account with pooled storage reports
the whole organisation's limit and usage, not the user's share.

An unlimited account makes the pool's sums meaningless. With as many of
them as a stripe has shards, the pool's room is unlimited and rebalancing
(ADR-0037) has nothing to even out; with fewer, rebalancing fills them as if
they never ran out, and placement weighs each as much as the roomiest
account. The quota was optional, empty meant unlimited, and nothing said
why the Space card showed rebalancing could add nothing. On a pay-per-byte
provider it also left spend unbounded.

## Decision

**An account in the pool has a size: the provider reports one, or the
administrator sets one** -- the most the pool may store in it, the
existing quota.

- A provider says whether it reports sizes (`Provider.ReportsSize`): Google
  Drive and folders do, S3 does not. Adding an S3 account without a size is
  refused before the endpoint is reached.
- Adding an account of any other provider that reports no size is refused
  too, after the probe -- except a Google account, which is added after its
  sign-in all the same: the sign-in is done, and the web app asks for its
  size at once. Until it has one (`Account.NeedsSize`), it joins no pool:
  creating, importing or adding to a pool refuses it.
- The size of an account that reports none cannot be cleared.
- For an account that reports its size, the size stays optional: the add
  form and the Limits dialog offer *All the space the account has free* or
  *Up to a size*. For a Drive account the first warns that a Workspace
  account reports its organisation's storage.
- An account that stops reporting a size while in the pool -- a Drive
  account moved to unlimited storage -- keeps working. Its card and the
  Space card say it has no size and how to set one.

Layer 1 is unchanged: it still counts an account with no known size as
unlimited. The rule keeps the pool from having one.

## Consequences

- Every pool's room and rebalancing estimates are finite, and rebalancing
  works across S3 accounts.
- An administrator adding an S3 bucket decides how much TritonDrive may
  store in it, which also bounds what it costs.
- The bench gives its S3 and unlimited Drive accounts a size
  (`size:` in a topology, passed when the account is added). The speed
  topology gives every account the same one, so the pool places data
  across them evenly, as it did when it counted them unlimited.
- Tests: `TestAccountsNeedASize`, `TestGoogleAccountWithNoLimit`, the web
  app's account and pool tests, and `TestSmokeAccountsHaveASize` end to end.
