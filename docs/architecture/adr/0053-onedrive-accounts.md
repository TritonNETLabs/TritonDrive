# ADR-0053: OneDrive accounts

**Status:** Accepted — 2026-12-06. Builds on ADR-0006 (drivers are
compile-time plugins), ADR-0014 (real drivers, and how accounts are
added), ADR-0037 (the owner's reserve and daily limits), ADR-0038 (every
account in the pool has a size), ADR-0041 (accounts that stop answering,
refuse or fill up), ADR-0042 (new credentials for an account in use) and
ADR-0050 (alerts). Adds a Layer 1 driver, `backend/onedrive`, and changes
Layer 4's cloud accounts (L4-R2).

## The problem

- Many people have a Microsoft 365 Personal or Family plan. Each person
  on it has 1 TB of OneDrive. A Family plan is six people: six accounts,
  6 TB, already paid for.
- TritonDrive could only use Google Drive, S3-compatible buckets and
  folders. OneDrive space sat unused.
- Microsoft's sign-in differs from Google's in three ways that matter:
  - **The refresh token changes.** Each time it is used, Microsoft gives a
    new one. An old one may stop working at any time, and every one stops
    90 days after it was issued if it is never used. TritonDrive must keep
    the newest, across restarts.
  - **The app's secret expires.** A Microsoft app's client secret lasts two
    years at most. When it expires, every OneDrive account stops at once,
    though each person's sign-in is still good.
  - **Deletes go to the recycle bin** by default, and the bin counts
    against the account's space for 30 days.

## The decision

### Personal accounts, through the operator's own app

- The operator registers their own app in Microsoft Entra, as for Google
  (ADR-0014). Settings asks for its application (client) ID, a client
  secret, and the date the secret expires. Both are sealed by Layer 2, like
  Google's client. Settings shows the redirect URI to register:
  `<TD_PUBLIC_URL>/api/oauth/microsoft/callback`.
- Sign-in goes through the `/consumers` authority: personal Microsoft
  accounts only. Work and school accounts are left out (see *Left out*).
- The app asks for three permissions, and no more:
  - `Files.ReadWrite.AppFolder`: the app's own folder in OneDrive. It sees
    nothing else of the person's files.
  - `offline_access`: a refresh token, so it keeps working.
  - `User.Read`: the account's address, which names its failure domain.
- The app's folder shows in the person's OneDrive as *Apps → (the app's
  name)*. Unlike Google's hidden folder, they can see it. The ops guide
  says not to touch it.

### One way to sign in, for Google and Microsoft

- Adding an account, and signing it in again for new credentials
  (ADR-0042), go the same way for both clouds. The server's `signIn` holds
  what differs: endpoints, scopes, labels, the setting the client is kept
  in, and the failure domain's prefix.
- Google's routes are unchanged. Microsoft's mirror them:

| Route | Does |
| --- | --- |
| `POST /api/accounts/microsoft` | Starts adding a OneDrive account: `name` and `quota`; answers the sign-in `url` |
| `POST /api/accounts/{name}/microsoft` | Starts signing an account in again, as the same Microsoft account |
| `GET /api/oauth/microsoft/callback` | Where Microsoft sends the browser back |
| `GET /api/settings/microsoft` | The app: `client_id`, `configured`, `redirect_url`, `expires` |
| `PUT /api/settings/microsoft` | Sets the app: `client_id`, `client_secret`, `expires` |
| `GET /api/accounts` | A OneDrive account also has `bin`: the bytes in its recycle bin |

- Signed in again as another Microsoft account is refused, as for Google:
  it is other storage.

### Keeping the newest refresh token

- `backend.Config` gains `SaveSettings(ctx, old, new)`. A driver calls it
  when the provider replaces a setting on its own. OneDrive's driver calls
  it with each new refresh token.
- The server keeps the new values only where the account still holds the
  old ones. So a driver opened with older settings -- a probe, a speed
  test -- never overwrites newer ones.
- The pool, *Refresh*, the five-minute check and the speed test pass it.
  The check when an account is added, or signed in again, does not: its
  new settings aren't stored yet. The token from the sign-in still works
  for 90 days, and the pool saves a newer one the first time it uses it.
- Saves run in the background, so no request waits on one. A save that
  fails is tried again with the next token.

### The app's secret

- Settings asks when the secret expires. 14 days before, an alert says so,
  and how to make a new one. When it has expired, the alert is urgent.
  Neither goes out while no OneDrive account exists.
- When Microsoft refuses the secret (`AADSTS7000222` and the like), the
  driver's error says `SecretRefused`. The account card and the alert say
  "App secret refused", and that the fix is a new secret in Settings, not
  a new sign-in. The card has *Open Settings*.
- A new secret, saved in Settings, goes to every OneDrive account of that
  app at once. Each is checked with it, its usage recorded and its old
  error cleared, and the pool reloads. No one signs in again.

### Storing objects

- Objects go in the app's folder, spread over 256 folders by a hash of
  their name. No folder gets too big to list, and names never clash
  though OneDrive ignores case.
- A folder is made the first time an object goes in it. If it has gone, it
  is made again and the upload tried again.
- Up to 4 MiB, an object goes up in one request. Larger ones go through an
  upload session, in pieces of 10 MiB (a multiple of the 320 KiB Graph
  asks for).
- A read follows the download address Graph sends it to. That address
  takes a byte range; Graph itself does not.

### Deletes and the recycle bin

- A delete uses `permanentDelete`, so it takes no room in the bin. If
  OneDrive refuses that, the driver uses a normal delete from then on,
  and deleted objects go to the bin.
- OneDrive empties the bin after 30 days. Until then its size counts as
  used. The card shows it: "X of the used space is in the recycle bin.
  Microsoft empties it after 30 days."
- `backend.Usage` gains `Bin`, the part of `Used` in the recycle bin, and
  the pool's status reports it per account.

### Space, limits and failure domains

- Space: OneDrive reports the total and what is left. Used is total minus
  left: this counts Outlook.com mail and the bin, which share the space.
  The owner's reserve (ADR-0037) applies as for Google.
- No daily limits are set by default: Microsoft publishes none for
  personal accounts. The operator can set some under *Limits*.
  Throttling slows the account, as for others.
- The failure domain is `microsoft/<address>`. Six Family members are six
  domains. But one lapsed payment shrinks all six at once to 5 GB each,
  so the ops guide warns of that.

### Errors

| From OneDrive | Is |
| --- | --- |
| 429, 509, or 503 with Retry-After | `ErrThrottled`, waiting as long as it says |
| 507, `quotaLimitReached`, `insufficientStorage` | `ErrCapacity` |
| 401 from Graph, or the token endpoint refusing the refresh token | `ErrCredentials`: *Sign-in refused* |
| The token endpoint refusing the client secret | `ErrCredentials`, with `SecretRefused`: *App secret refused* |
| 409, 423, other 5xx | `ErrUnavailable` |

## Not yet checked against Microsoft

The driver follows Microsoft's documentation, and cloudsim acts as it
says. Four things only a real personal account can confirm:

- whether an upload to a missing folder makes it (the driver makes it
  first, so either way works);
- whether `permanentDelete` works on free accounts (if not, the driver
  falls back to the bin);
- whether "used" includes the recycle bin;
- how big a one-request upload may be: the documentation now says 250 MB,
  where it said 4 MB (the driver sends one request only up to 4 MiB, so
  either way works).

## Left out

- Work and school accounts (OneDrive for Business, SharePoint). They need
  the organisation's consent and another authority.
- A certificate instead of a client secret.
- Signing in without a public URL (device code).
- Daily limits from Microsoft: none are published.

## Consequences

- OneDrive is a fourth kind of cloud account, in the web app, the API and
  the bench.
- An operator has one more date to watch: the secret's expiry. The alert
  covers it.
- A OneDrive account's used space can grow by what TritonDrive deleted,
  for up to 30 days, if `permanentDelete` is refused. The card shows it.
- The bench has a Microsoft stand-in: cloudsim answers
  `login.microsoftonline.com` and `graph.microsoft.com`, gives a new
  refresh token at every refresh, can make old ones lapse, replace the
  app's secret and refuse permanent deletes.
