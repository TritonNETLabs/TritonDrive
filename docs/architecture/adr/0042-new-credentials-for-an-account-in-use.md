# ADR-0042: New credentials for an account in use

**Status:** Accepted — 2026-12-03. Amends Layer 4's cloud accounts
(L4-R2): an account keeps its name, its place in the pool and its data when
it gets new credentials -- a Google Drive account by signing in again as
the same Google account, an S3 account by taking its new key -- and
ADR-0041's consequence that a Drive account in the pool cannot be signed in
again.

## Context

ADR-0041 made an account whose provider refuses its credentials say so on
its card, and kept it out of placement until a request to it succeeds. But
nothing could give it credentials that work:

- **Google ends sign-ins.** A grant is revoked when its user removes the
  app's access, and, for an OAuth client whose consent screen is in
  *Testing*, its refresh token expires after 7 days. A revoked grant's
  refresh token stays revoked: only signing in again gives a new one. But
  Google's sign-in in TritonDrive only added accounts, and refused the name
  of one already registered.
- **S3 keys are replaced.** An administrator who rotates a key, or deletes
  one that leaked, leaves TritonDrive with a key that no longer exists, and
  an account's settings could not be changed, only its limits.

Deleting the account and adding it again was the only way out, and it
throws away the pool's record of every shard on it: the account leaves the
pool, and its shards are rebuilt elsewhere. On the bench, the losses
suite's revoked accounts came back only because cloudsim took the old
refresh token back once the revocation was lifted, which Google does not.

## Decision

- **A Drive account signs in again.** `POST /api/accounts/{name}/google`
  starts Google's sign-in for a registered Drive account, suggesting its
  own address (`login_hint`). The sign-in in progress records that it is
  one again (`oauth_states.again`, the system database's migration 9). On
  the way back, the Google account signed in must be the account's own --
  its failure domain, `google/<address>` -- or the sign-in is refused,
  naming both addresses, and nothing changes; a different Google account
  is different storage, to add as an account of its own. Google's callback
  sends the browser on to `/#/accounts?signed_in=<name>`.
- **Other accounts take new credentials.** `PUT /api/accounts/{name}/credentials`
  with `{"settings": {...}}`: settings left out or empty keep their values.
  A provider marks the settings that are credentials (`Field.Credential`:
  S3's access key and secret), which the web app asks for. Settings that
  name other storage -- another endpoint, bucket or prefix, so another
  failure domain -- are refused, as is a Drive account, which signs in
  again instead.
- **New credentials are checked before they are kept** (`recredential`,
  holding the pool's lock):
  - The account is reached with them, as when it was added: a refused key
    or a mistyped secret is refused, and nothing changes.
  - A pool member the pool keeps shards on must hold some of the pool's
    data -- its superblock, a snapshot, a shard -- as seen with them: one
    object listed under the pool's prefix (`td/<pool>/`) is enough. Valid
    credentials for the same storage can still see none of it: a sign-in
    through another OAuth client, which has an application folder of its
    own, or a key an S3 policy confines to another prefix. Taken, they
    would have turned every block with a shard there into a degraded one,
    and with a second account gone, lost.
  - Then they are sealed and stored (`Tx.SetAccountSettings`), the
    account's usage recorded, which clears its error, and the pool opened
    again with them, which starts its health afresh: the refusal ends at
    once, not at the next usage refresh.
- **The web app** offers *Sign in again* (Drive) or *Change key* (S3;
  *Change credentials* for another provider with credentials) in a refused
  account's alert on its card and in its menu. The key dialog asks only for
  the credentials, the access key filled in; signed in again, the accounts
  page says the account uses its new access from now on.

## Consequences

- A revoked Drive grant or a replaced S3 key is fixed from the web app, in
  place: no data moves, and the account is healthy at once. On the bench,
  the files written while it was refused read back, and it takes new data
  again.
- Moving an account to other storage -- another bucket, another Google
  account -- is still adding that as a new account and draining the old.
- The operations guide advised keeping the OAuth consent screen in
  *Testing* for a personal NAS, which ends every Drive sign-in after 7
  days. It now says to publish it: TritonDrive's one scope, its
  application folder, is one Google counts as non-sensitive. Signing in
  again covers an account signed in while it was in *Testing*.
- Signing in again, or a new key, opens the pool again, as adding an
  account to it does.
- The check for the pool's data lists one object; an account the pool keeps
  no shards on yet skips it.
- The bench's cloudsim now revokes a Drive grant as Google does: for good,
  its refresh and access tokens retired; lifting the revocation gives
  nothing back, and a new sign-in gives a new refresh token. It replaces an
  S3 account's key (`POST /accounts/{name}/keys`): the old one is unknown
  from then on, and the new one acts as the account's first identity, which
  owns its bucket.
- Tests: `server.TestChangeCredentials` (a folder provider that answers
  only to its current key: other storage, a refused key and an unknown
  setting refused, the key unchanged; a key that sees none of the pool's
  data refused; the new key healthy at once, every file read, new shards
  on the account) and `TestGoogleSignInAgain` (the account's address
  suggested; another Google account refused and the token unchanged;
  another user's sign-in refused; the new token kept and refreshed with);
  `httpapi.TestGoogleSignInRedirects` (the hint, `signed_in`, an unknown
  account, a Drive account's credentials changed directly); `gdrive`'s
  `login_hint`; the system store's tests (`SetAccountSettings`, a sign-in's
  `Again`); the web app's tests of signing in again from a card and the
  menu, the banner, and a new key refused, then taken. Accepting another
  Google account, ignoring the sign-in's mode, not suggesting the address,
  accepting other storage, not looking for the pool's data, not opening the
  pool again, appending settings instead of replacing them, or not keeping
  the sign-in's mode, one of them fails. On the bench, cloudsim's
  `TestDriveFaults` and `TestNewKey` (with a revoked grant's access tokens
  kept, no new grant for a sign-in after a revocation, a grant given back
  when the revocation is lifted, or a new key that does not own the
  bucket, one of them fails), the drivers' conformance tests (a
  Drive account revoked, still refused once the revocation is lifted,
  signed in again), and the losses suite's `TestLossDriveCredentialsRevoked`
  and `TestLossS3CredentialsRevoked`: refused, a refresh alone does not end
  it, another Google account or the new key mistyped is refused and changes
  nothing, then signed in again or given the key, the account is healthy at
  once, the files written meanwhile read and it takes new data.
