# Layer 4 — the server and web application: requirements and design

Layer 4 is how a person runs the NAS: the `tritond` daemon's control plane,
its REST API, and the React web application served from it.

## Requirements

| # | Requirement |
| --- | --- |
| L4-R1 | **First-run setup and sign-in.** The first visit creates the administrator; afterwards every API call needs a session (HttpOnly cookie, bcrypt-hashed passwords). Every user with a password signs in, administrators to the dashboard and everyone else to *My shares* (ADR-0051). Setup then asks how TritonDrive unlocks after a restart -- the security level (ADR-0049) -- saving a recovery key first (two at Recovery key only) and, at Your network, adding the Tang server; *Settings → Security level* changes it with the password, unless `TD_SECURITY_LEVEL` sets it. While locked, the web app shows a locked page that unlocks with a sign-in the level allows or a recovery key or passphrase. |
| L4-R2 | **Cloud accounts.** Register Google Drive (OAuth sign-in), S3-compatible (AWS, R2, B2, Wasabi, MinIO) and local-folder accounts; test the connection before saving; show capacity, used and free space; set a limit; credentials sealed by Layer 2 at rest; new credentials for an account in use -- a Drive account signed in again as the same Google account, an S3 account's new key -- checked, then used at once (ADR-0042). |
| L4-R3 | **Storage pool.** Create a pool from registered accounts; see which redundancy profiles the accounts allow; add accounts later; drain accounts before removal; status (health, usage, degraded blocks, lost blocks and the files they leave unreadable, scrubs, snapshots, background work, small blocks packed and waiting to upload; each account full, refusing its credentials or not answering, ADR-0040 and ADR-0041); import an existing pool found in registered accounts. |
| L4-R4 | **Volumes.** Create, set the size limit of, and delete volumes; choose each volume's redundancy; show usage and free space. A volume may be private (ADR-0045): locked after a restart until a member or an administrator signs in with a password, or opens it with a password, recovery key or passphrase; locked again by hand. An administrator may choose Tang servers that open it with no one signing in, while one answers (ADR-0048). After it's made (ADR-0052), its protection changes -- new files at once, the files there moving in the background within the accounts' daily limits and through restarts, with room for the whole volume needed and its progress on the card -- it is renamed, its shares going on, and a normal volume is made private. |
| L4-R5 | **Users and shares.** Create users; create shares (volume + folder) with per-user read-write or read-only access over WebDAV and SFTP; show the addresses and how to connect. Service accounts (ADR-0046) for unattended clients: no password and no sign-in; a token, shown once and replaceable, that opens the private volumes of their shares. |
| L4-R6 | **File browser.** List, upload, download, create folders, rename and delete files in a volume from the browser. Symbolic links show with their targets (ADR-0024): one to a folder opens it, one to a file downloads it, one that leads nowhere in the volume is shown but not followed; renaming and deleting act on the link. A file with hard links shows how many names it has, and deleting one of them says the file stays under the others (ADR-0025). Users who aren't administrators browse their shares the same way, from *My shares* (ADR-0051). |
| L4-R7 | **Recovery.** Recovery keys and passphrases, each a key slot opening the master keys (ADR-0044), added and removed after re-entering the password, a new recovery key shown once; a pool imported on a new machine with either; the master key rotated from Settings; the pool's metadata snapshots include the control-plane database, sealed. |
| L4-R8 | **One container.** The daemon serves the API, the web application, WebDAV, SFTP and NFS; state lives in one data directory volume. SMB runs Samba beside it in the same container, in the `runtime-smb` image (ADR-0020). |
| L4-R9 | **Sign-in through an OpenID Connect provider** (optional; ADR-0015). Members of one provider group are administrators, with no setup page; everyone else the provider admits sees the shares they can use and makes their own share password; password sign-in to the web application is off; key slot changes and a rotation need a fresh sign-in at the provider; a one-time login link printed by `tritond login-link` is the way in when the provider is down. |
| L4-R10 | **Speed and monitoring** (ADR-0017). Show each account's download and upload speed, response time, failures and throttling from recent traffic, with a speed test on demand; show the pool's read and write speed and cache hit rate; export these and the pool's state to Prometheus behind a token; serve Go's profiler on a separate, opt-in address. |
| L4-R11 | **SMB and NFS** (ADR-0020). Shares list NFS client networks (read-only or read-write; never every address); SMB passwords are made at random and shown once, by the person or by an administrator for a user who does not sign in here, and can be removed; `/api/state` says which protocols are on, and shares show their SMB and NFS addresses and how to connect. |
| L4-R12 | **Volume snapshots** (ADR-0021). Each volume shows its snapshot schedule and the space only snapshots hold; administrators change what the schedule keeps and the lock, take, browse and delete snapshots (locked ones cannot be), and restore a file, a folder or the whole volume, in place or beside; the file browser switches between the current files and any snapshot, read-only. Deletions, restores and schedule changes are logged. |
| L4-R13 | **Owners, groups and permissions** (ADR-0026). Users show their ids; administrators make groups and choose their members; each NFS client network names the user its clients act as. The file browser shows owners and which entries have permissions of their own, and a Permissions dialog changes an entry's owner, group and ACL, as Windows' Security tab does, optionally for everything inside a folder. The file browser acts as the server, so no ACL keeps an administrator out. For everyone else it acts as them (ADR-0051). |
| L4-R14 | **Locks across protocols** (ADR-0028). The file browser is held to other protocols' locks and says a file is in use (423, `in_use`); a share can turn SMB client caching off for files edited over several protocols at once, and new shares start with it off (ADR-0036). |
| L4-R15 | **Files in use** (ADR-0030). Administrators see every lock held, over every protocol -- the file, who holds it, the kind and range, since when, until when -- and release one a WebDAV or NFS client left behind, after confirming; SMB locks are shown but not releasable. Other users see none of it. *How to connect* drops `nolock` from NFS mount commands when NFS clients can lock. |
| L4-R16 | **NFSv4.2** (ADR-0031). *How to connect* gives Linux `mount -t nfs -o vers=4.2,port=…` and keeps the NFSv3 command for macOS and older systems, with `nolock` when the server cannot take NFSv3 locks. The NFS port serves NFSv4 whatever `TD_NFS_LOCKS` says, and NFSv4 clients' locks are saved and restored whenever NFS is on. Files in use lists them, held by "*client* over NFSv4", and releases them. |
| L4-R17 | **S3** (ADR-0032). The daemon serves S3 on `TD_S3_LISTEN` (`:9000` by default; `off` turns it off), with the web server's certificate, at the endpoint `TD_S3_PUBLIC_URL` names or one made from the public URL's host and the S3 port; `/api/state` and every share show it. People make and delete their own S3 access keys -- named for the tool or computer, secret shown once, last use shown -- on My shares and Settings, and administrators do the same for any user from the users list. *How to connect* gives the endpoint, the bucket, an AWS CLI command and rclone's settings, and warns of share names strict S3 tools refuse as bucket names. |
| L4-R18 | **Alerts** (ADR-0050). Administrators choose where TritonDrive sends alerts -- email, ntfy, or a webhook as JSON, Discord or Slack; up to 10, each for every alert or urgent ones only, with a test -- in *Settings → Alerts*, which also shows what is wrong now and the last 50 messages. Urgent alerts (locked after a restart, files that can't be read, an account refusing its sign-in, the pool's records not saved for 2 hours) go at once and again each day; warnings (an account not answering or full, the pool or a volume nearly full, missing copies, a Tang server not answering, a task that keeps failing) once they last; "Fixed:" when they go. Alert secrets are kept unsealed, so a locked node still sends; removing a destination tells it so first; destinations travel with the pool. |
| L4-R19 | **Users in the web app** (ADR-0051). Every user with a password signs in to the web app; service accounts have none. Everyone else sees *My shares*, where *Browse* opens a share's files: list, upload, download, new folder, rename, delete -- inside the share's folder only, as themselves, so permissions apply and what they make is theirs; a read-only share only reads; a locked private volume's share says so and opens with their password. Versions, restores, owners and permissions stay with administrators. Anyone changes their own password under *Settings → Password* with the current one: this browser stays signed in, the others are signed out, the old password stops working over WebDAV and SFTP at once, and their private volumes, locked or not, open with the new one. With an identity provider nothing changes. |

## Design

- **`internal/server`** is the control plane (ADR-0012): the pool lifecycle
  over a swappable Layer 1, the profile catalogue, background jobs (drain,
  scrubs), maintenance (snapshots with sealed `metadata` and `system`
  attachments, purging released blocks), and `adapter.Directory` for the
  shares. Its records live in **`server/systemstore`** (ADR-0016): an
  interface of units of work -- `View` for reads, which run in parallel,
  `Update` for changes -- with a SQLite driver (`sqlitesystem`,
  `system.db`) and a conformance suite (`systemtest`) for any other. The
  server never touches database files: drivers create, install, set aside
  and remove them, and `TD_DATABASE` chooses the driver for all three
  stores.
- **`adapter/httpapi`** maps HTTP to the server. JSON in and out; errors are
  `{"error": "...", "code": "..."}` with a meaningful status (`no_pool` 409,
  `no_space` 507, `invalid` 400, `not_found` 404, `conflict` 409, `denied`
  403, `unavailable` 502). Every request that changes something needs the
  header `X-TritonDrive: 1` (CSRF defence); the session cookie is
  `SameSite=Lax` so Google's redirect carries it back.
- **`web/`** is React + TypeScript built with Vite into
  `src/internal/webui/dist`, embedded by `internal/webui` (strict CSP,
  immutable caching of hashed assets, a placeholder page when not built).
  Hash routing, no client-side router dependency; a small `fetch` client
  with typed calls.
- **`internal/auth`** is the OpenID Connect client (discovery, PKCE, ID
  token checks, profile and groups claims); `server` turns an identity into
  a user, a role and a session. Sessions record their kind (`password`,
  `sso`, `link`) and when the person last authenticated. Routes are open,
  for any signed-in user (`/api/me…`), or for administrators (the rest);
  a user who is not an administrator gets `403 admin_only`. A key slot change
  or rotation without a fresh enough sign-in gets `403 reauth`.
- **`cmd/tritond`** reads `TD_*` environment variables, opens the key slots
  with this node's key (`TD_KEK`, or `kek.key`, made with the slots on first
  start; ADR-0044), and serves HTTP (or HTTPS with `TD_TLS_CERT`/`TD_TLS_KEY`)
  and SFTP; `tritond healthcheck` serves the image's health check and
  `tritond login-link <administrator>` prints a one-time sign-in link.
- **`internal/observability`** (ADR-0017) measures the node: a wrapper
  around each account's driver (Prometheus counters and histograms, and a
  per-account speed tracker of 60 one-minute buckets), wrappers timing the
  three stores, the pool's block traffic, share and API requests. The
  server adds the pool's state on scrape (`poolCollector`, cached 15 s),
  runs speed tests and reports `Performance`. `tritond` serves `/metrics`
  behind `TD_METRICS_TOKEN` and pprof on `TD_DEBUG_LISTEN`. The web app
  (`web/src/speed.tsx`) refreshes `/api/performance` every 15 seconds on
  the accounts, pool and overview pages.

### Web design system

- **Tokens** (`web/src/styles.css`): every colour, radius and shadow is a CSS
  variable on `:root`, redefined for dark mode. The theme follows the system
  unless the person picks light or dark (sidebar toggle or Settings), saved in
  `localStorage` and applied before first paint (`web/src/theme.ts`).
- **Components** (`web/src/components.tsx`): buttons with loading state,
  badges and status dots, capacity and usage meters, stat tiles, cards,
  empty states, skeleton loaders, alerts, modals, confirmation dialogs, "…"
  action menus (fixed-position, keyboard navigable), copy-to-clipboard fields
  and toasts. Pages compose these; they do not style themselves.
- **Icons** are lucide-react (only the icons used are bundled); the **font**
  is Inter, bundled with the app because the CSP allows only same-origin
  fonts.
- Layout: a sticky sidebar (a drawer below 860 px), cards in responsive
  grids, tables that hide secondary columns on narrow screens.

### API

| Area | Endpoints |
| --- | --- |
| Session | `GET /api/state` (includes how people sign in; `locked`, `level` and `unlock_error`, ADR-0049), `POST /api/setup`, `POST /api/login`, `POST /api/logout`, `GET /api/me` |
| Security level (ADR-0049) | `POST /api/unlock` (no session: `username` and `password`, or `secret`, a recovery key or passphrase; a sign-in's session cookie with it; `locked` and `error` while the pool doesn't open yet), `GET /api/security` (`level`, `also`, `env`; `wanted` and `pending` while a level waits; `imported`, the level of the machine an imported pool came from, until an administrator chooses), `PUT /api/security` (`level`, `also`, with `password` or after a fresh sign-in at the provider; 409 with the reason when refused; ends `imported`), `DELETE /api/security/imported` (keeps this node's level; 204). While locked every other route but setup and sign-in answers 503 `node_locked` |
| Provider sign-in | `GET /api/auth/oidc/start?reauth=1&return=<page>`, `GET /api/auth/oidc/callback`, `GET /api/auth/link?token=` (all redirect back to the web application, with `error=` or `confirmed=1` in the page's query) |
| Own shares | `GET /api/me/shares`, `POST /api/me/share-password`, `POST/DELETE /api/me/smb-password` (any signed-in user) |
| Own files (ADR-0051) | `GET/DELETE /api/me/files/{share}?path=`, `GET/PUT /api/me/files/{share}/content?path=`, `POST /api/me/files/{share}/mkdir`, `POST /api/me/files/{share}/move`, `POST /api/me/files/{share}/open` `{password}` (204: opens the locked private volume the share is on; errors give the share's name, not the volume's): a share of theirs, by name, as them, from its folder (404 "You have no share named …" otherwise); a read-only share's writes are `403 denied`; a locked private volume's are `403 volume_locked`; paths in errors as the share sees them; no owners or groups in listings |
| Own password (ADR-0051) | `POST /api/me/password` `{current, password}`: 200 with the user and a new session cookie; the other password sessions end; `403 denied` for a wrong current password (after 200 ms), `400 invalid` for the same or a short one, `409 conflict` with an identity provider |
| Accounts | `GET /api/providers`, `GET/POST /api/accounts`, `POST /api/accounts/test`, `POST /api/accounts/{name}/refresh`, `PATCH/DELETE /api/accounts/{name}`, `POST /api/accounts/google`, `POST /api/accounts/{name}/google` (sign in again), `PUT /api/accounts/{name}/credentials`, `GET /api/oauth/google/callback`, `GET/PUT /api/settings/google` |
| Pool | `GET/POST /api/pool`, `POST /api/pool/accounts`, `POST /api/pool/accounts/{name}/drain`, `DELETE /api/pool/accounts/{name}`, `GET /api/pool/lost`, `POST /api/pool/scan` (what each pool's import needs: `keys`, `unlock`), `POST /api/pool/import` (`secret`: a recovery key or passphrase), `POST /api/pool/scrub`, `POST /api/pool/snapshot`, `GET /api/profiles` |
| Volumes | `GET/POST /api/volumes` (`private`, `locked`; `private` to create one, ADR-0045), `PATCH/DELETE /api/volumes/{name}` (`quota`, `snapshots` schedule, `profile`, `name`, any of them; the name last, ADR-0052), `POST /api/volumes/{name}/private` (ADR-0052); a volume whose files are moving to a new profile has `moving` (`from`, `to`, `done`, `total`, and while it waits `paused`, `paused_until`, `error`), `POST /api/volumes/{name}/open` (`password`: the user's, or for an administrator a recovery key or passphrase) and `POST /api/volumes/{name}/lock`, by an administrator or a holder; a locked volume's files answer 403 `volume_locked` |
| A service account's client (ADR-0046) | `GET /api/service/shares` (`?share=`) and `POST /api/service/open` (`{"share"}`, optional), with `Authorization: Bearer TDSA1-...` and no session: the account's shares and their volumes' state, after opening those it holds; 401 `bad_token`, 403 `volume_locked` for one still locked |
| Snapshots | `GET /api/volumes/{name}/snapshots?held=true` (newest first; `held` reads every file record, so only when asked), `POST /api/volumes/{name}/snapshots`, `DELETE /api/volumes/{name}/snapshots/{id}` (409 `locked`), `POST /api/files/{volume}/restore`; `?snapshot=<id>` on the file listing and download reads that snapshot |
| Users, shares | `GET/POST /api/users`, `PATCH/DELETE /api/users/{name}`, `POST/DELETE /api/users/{name}/smb-password`, `GET/POST /api/users/{name}/s3-keys`, `DELETE /api/users/{name}/s3-keys/{key}`, `GET/POST /api/shares`, `PUT/DELETE /api/shares/{name}` (with `nfs_clients`, `smb_no_caching`, `nfs_wait`), `POST /api/service-accounts` (`name`; answers the user and its token) and `POST /api/service-accounts/{name}/token` |
| S3 keys | `GET/POST /api/me/s3-keys`, `DELETE /api/me/s3-keys/{key}`: a person's own; a new key's secret is in the reply to its POST alone |
| Files | `GET/DELETE /api/files/{volume}?path=`, `GET/PUT /api/files/{volume}/content?path=`, `POST /api/files/{volume}/mkdir`, `POST /api/files/{volume}/move` |
| Speed | `GET /api/performance` (every account's recent speed, history and latest speed test; the pool's traffic; the cache), `POST /api/accounts/{name}/speedtest` |
| Keys | `GET /api/keys` (slots, master keys, whether the pool's copy is saved, the last rotation), `POST /api/keys/recovery` (the key in the reply alone), `POST /api/keys/passphrase`, `DELETE /api/keys/slots/{id}`, `POST /api/keys/rotate` (202, followed through `GET /api/keys`): each with `password`, or after a fresh sign-in at the provider (ADR-0044) |
| Tang servers (ADR-0048) | `GET /api/tang` (each server's trusted thumbprints, the volumes it opens and whether each is bound, its last answer or error, `untrusted`), `POST /api/tang/check` (`url`: the thumbprints to compare with `tang-show-keys`), `POST /api/tang` (`url`, `thumbprint`), `POST /api/tang/{id}/trust` (`thumbprint`), `DELETE /api/tang/{id}` (409 while it opens a volume), `PUT /api/volumes/{name}/tang` (`servers`, ids; none to stop): each change with `password`, or after a fresh sign-in at the provider |
| Shares | `/dav/<share>/` (WebDAV); SFTP, NFS (`TD_NFS_LISTEN`), S3 (`TD_S3_LISTEN`) and SMB (Samba, port 445 in the `runtime-smb` image) on their own ports |
| Alerts (ADR-0050) | `GET /api/alerts` (destinations without their secrets, a webhook's address cut after its host; `problems`, what is wrong now; `log`, the last 50 messages, newest first, with each destination's result), `POST /api/alerts` (201), `PUT /api/alerts/{id}` (secrets left empty, and the address as shown, keep the saved ones; the kind can't change), `DELETE /api/alerts/{id}` (204, after a last message there), `POST /api/alerts/test` (a destination, saved with its `id` or not; 204, or 502 `unavailable` with why). A bad destination is refused with 400 and a sentence |
| Monitoring | `GET /metrics` (Prometheus, `Authorization: Bearer <TD_METRICS_TOKEN>`); `/debug/pprof/` and `/metrics` on `TD_DEBUG_LISTEN` |

### Redundancy profiles

| Profile | Layout | Needs | Survives losing | Space per GB |
| --- | --- | --- | --- | --- |
| single | 1 copy | 1 account | nothing | 1 |
| mirror | 2 copies | 2 | 1 account | 2 |
| mirror3 | 3 copies | 3 | 2 accounts | 3 |
| parity | Reed-Solomon 2+1 | 3 | 1 account | 1.5 |
| parity2 | Reed-Solomon 4+2 | 6 | 2 accounts | 1.5 |

## Scenario-to-test matrix

| Scenario | Test |
| --- | --- |
| Setup once, sessions sliding and expiring, admins only, logout | `server.TestSetupAndSessions`, `httpapi.TestSessionFlow` |
| Users: validation, last administrator protected, password change ends sessions and cached share sign-ins | `server.TestUsers` |
| Accounts: providers and fields, probe reports space and existing pools, duplicates by name or storage, unreachable providers, refresh records failures, limits | `server.TestProvidersAndAccounts` |
| Google sign-in: client settings, state single-use, bound to the admin, expiring; domain from the email | `server.TestGoogleAccounts`, `httpapi.TestGoogleSignInRedirects` |
| New credentials (ADR-0042): a Drive account signed in again as itself, its address suggested, another Google account refused; an account's new key, other storage, a refused key and one that sees none of the pool's data refused, the new one used at once | `server.TestGoogleSignInAgain`, `server.TestChangeCredentials`, `httpapi.TestGoogleSignInRedirects` |
| Without a pool, every pool operation says so | `server.TestNoPoolYet` |
| Pool: create, profiles available by account count, volumes, grow with an open file surviving the swap, drain, refuse draining below need, remove, scrub | `server.TestPoolLifecycle` |
| Restart reopens the pool; a missing placement database is an error | `server.TestRestartReopensPool` |
| Shares: validation, folder created, addresses, grants, updates, deleted users and volumes | `server.TestShares` |
| Import on a new machine restores volumes, files, shares and users; the wrong key is refused cleanly; with a recovery key or a passphrase, keys this machine holds, a pool from before key slots, a tampered slot table refused (ADR-0044) | `server.TestImportPool`, `TestImportWithKeySlots`, `TestImportHeldKeys`, `TestImportLegacyPool`, `TestImportTamperedSlots` |
| Key slots (ADR-0044): recovery keys and passphrases added and removed with the password again, the last way in kept, the pool's copy saved; a rotation of every file key and stored secret, going on after a restart, without a pool | `server.TestKeySlots`, `TestRotateKeys`, `TestRotationGoesOnAfterARestart`, `TestRotateWithoutAPool`, `httpapi.TestNASWorkflow`, `tritond.TestKeys` |
| Private volumes (ADR-0045): copies of the key for every administrator, member and recovery key; locked after a restart; opened by a member's share sign-in, an administrator, a recovery key; locked by a member or administrator; a holder who leaves loses their copy, and the volume gets a new key, after a restart too; one nobody could open refused; imported on a new machine, opened there | `server.TestPrivateVolumes`, `TestPrivateVolumeChangesWhileLocked`, `TestPrivateVolumeNeedsAHolder`, `TestImportPrivateVolume`, `httpapi.TestPrivateVolumeRoutes`, `systemtest`'s `VolumeKeys` |
| Service accounts (ADR-0046): no sign-in, password, share password or role; a token opens its shares' private volumes after a restart, listing does not; a new token stops the old and changes the volumes' keys, holding nothing while they are locked until someone opens them; deleting one changes them too; a share's NFS clients waiting while its volume is locked, kept when a change leaves it out; the routes; the Users card and the share dialog | `server.TestServiceAccounts`, `TestNFSWait`, `httpapi.TestServiceAccountRoutes`, `systemtest`'s users and shares, web `pages.test.tsx` |
| Tang servers (ADR-0048): added only with the thumbprint the server shows and the password, the binding checked with it at once, not twice; a volume opted in gets a copy, opens after a restart with nobody signing in, stays locked while the server is down and opens when it answers, Settings saying why; a rotation followed, signed by the old keys, and a restart after the old keys are deleted still opening it; new keys signed by none trusted waiting for an administrator; opted out, the copy gone and the key changed; opted in while locked, bound once opened; a deleted volume forgotten; the routes; Settings and the volume's card | `server.TestTangServers`, `TestTangOptInWhileLocked`, `httpapi.TestTangRoutes`, web `tang.test.tsx`; the bench's `TestRecoveryTangAfterARestart` |
| Security levels (ADR-0049): Administrator, Recovery key only and Your network (a test Tang server), each with a restart and the ways that unlock it; the Docker settings winning, a pinned Tang server added at start; people added and removed, the last administrator kept; NFS clients told to wait and SMB empty while locked; the variables; the routes; setup at each level, the locked page, Settings | `server.TestSecurityAdmin`, `TestSecurityRecovery`, `TestSecurityNetwork`, `TestSecurityEnv`, `TestSecurityPeople`, `TestSecurityLockedProtocols`, `TestParseSecurity`, `TestLockedHow`, `httpapi.TestSecurityRoutes`, web `security.test.tsx`; the bench's `TestRecoveryLevels` |
| Scheduled snapshots and purges run | `server.TestMaintenanceSnapshotsAndPurges` |
| API: CSRF header, routing, every endpoint, error statuses | `httpapi.TestCSRFAndRouting`, `TestNASWorkflow`, `TestStatusMapping` |
| Embedded UI, placeholder, security headers | `webui.TestBuiltApplication`, `TestPlaceholderWithoutBuild` |
| Provider sign-in: no setup page; administrators from the group, live; share users; 12-hour sessions; names from the provider, unique, never linked by name | `server.TestSSOAdministratorsComeFromTheGroup`, `TestSSONamesAndLinks`, `httpapi.TestSSOSignIn` |
| Provider sign-in refuses another sign-in's nonce, another client or issuer, expired or forged tokens, wrong codes, reused or stale states, and sign-ins finished in another browser | `server.TestSSORejectsBadAnswers`, `httpapi.TestSSOCallbackChecks` |
| Groups from UserInfo; no groups claim means no administrators | `server.TestSSOGroupsFromUserInfo` |
| With a provider: passwords and role changes off, local share-only users allowed | `server.TestSSOPasswordsAndRolesAreOff` |
| Key slot changes need a fresh sign-in at the provider (`prompt=login`, `auth_time`) | `server.TestSSOKeySlotsNeedAFreshSignIn`, `httpapi.TestSSOKeySlots` |
| Share passwords: made by the person, shown once, replace the old one; own shares only | `server.TestSharePasswords` |
| Users in the web app (ADR-0051): any user with a password signs in, and one who unlocks the node; the administrators' routes refused; their share's files as them, inside its folder (`..` and links leading out stop there), ACLs, what they make theirs, read-only refused, error paths as the share sees them; their own password changed with the current one, other sessions ended, private-volume copies sealed again while locked, a restart opened with the new one; none with a provider; the web app's *Browse*, a share's file browser read-write, read-only and locked, and *Settings → Password* | `server.TestChangePassword`, `TestSetupAndSessions`, `TestSecurityAdmin`, `TestSSOPasswordsAndRolesAreOff`, `httpapi.TestUsersInTheWebApp`, `TestChangeOwnPassword`, `TestSecurityRoutes`, web `myfiles.test.tsx`, `App.test.tsx` |
| Changing a volume (ADR-0052): protection changed with files and packs, every block moved; paused at daily limits until the next UTC day, going on when they rise and through a restart; cancelled by choosing the old one; refused without room; an alert after a stop that lasts. Renamed with its shares, a move under way, kept locks and a private volume's key copies following, finished after a restart, refused while locked. Made private: copies for its holders, file keys re-wrapped, locked after a restart. The routes, and the web app's dialogs and card | `server.TestVolumeProtectionChange`, `TestVolumeProtectionChangeWithPacks`, `TestVolumeProtectionChangeWaitsForDailyLimits`, `TestVolumeProtectionChangeCancelled`, `TestVolumeProtectionChangeRecordedThenRestart`, `TestVolumeProtectionChangeNeedsRoom`, `TestVolumeProtectionChangeStoppedAlerts`, `TestRenameVolume`, `TestRenameFinishesAfterARestart`, `TestRenamePrivateVolume`, `TestMakeVolumePrivate`, `httpapi.TestChangeVolumeRoutes`, web `pages.test.tsx`; the bench's `TestPoolProtectionChange…` scenarios and `TestRecoveryVolumeMadePrivateAfterARestart` |
| NFS networks: canonical form, IPv4-mapped and IPv6, every-address and duplicates refused, the most specific network decides, revocation; addresses; share users see none of it | `server.TestNFSShares` |
| SMB passwords: NT hash known answers, sealed at rest, user ids given once and never again, a new or removed password, a change signal, refused with SMB off; any share by name for Samba's root | `server.TestNTHash`, `TestSMBPasswords`, `TestNFSShares` |
| SMB and NFS through the API: state, NFS networks, SMB passwords by administrators and by people, SMB off | `httpapi.TestSMBAndNFS` |
| Owners, groups and permissions: groups made, changed and deleted; permissions shown and changed by name, with every kind of entry; a tree's replaced; removed; bad requests refused; a deleted group shown by its id; users' and NFS clients' ids; the dialogs and the groups section | `httpapi.TestPermissionsInTheFileBrowser`, `server.TestUserIDs`, `TestGroups`, `TestIDsAfterAnImport`, `TestGrantsActAsTheirUsers`, web `permissions.test.tsx` |
| Hard links in the file browser: the number of names, and deleting one name leaving the file | `httpapi.TestHardLinksInTheFileBrowser`, web `pages.test.tsx` |
| Files in use (ADR-0028): downloads, uploads, moves and deletes refused with 423 under another protocol's lock, downloads allowed under a shared one; the volumes' changes reaching the SMB mount across pool opens; SMB client caching per share, stored and imported | `httpapi.TestFilesInUse`, `server.TestFileChanges`, `sqlitesystem.TestConformance` (`systemtest`), web `pages.test.tsx` |
| The locks list (ADR-0030): every protocol's locks with path, holder, kind, range and time, the owner as a string; release through the protocol, SMB's refused, unknown ones not found; administrators only. The daemon: a WebDAV lock across a restart, listed and released; the port mapper telling the public NFS port, and `nfs_locks` in the state | `httpapi.TestLocksList`, `tritond.TestNASEndToEnd`, `TestNFSLocksServed`, `TestOptions` |
| NFSv4 (ADR-0031): the daemon serving it on the NFS port, the port mapper telling NFS version 4, with NFSv3 locks on and off; an NFSv4 lock across a restart with NFSv3 locks off, listed and released; *How to connect* giving Linux the NFSv4.2 command and NFSv3 for the rest, with nolock when NFSv3 clients cannot lock | `tritond.TestNFSLocksServed`, `TestNFSv4LocksAcrossRestarts`, web `pages.test.tsx` |
| The web app's *Files in use*: locks described, released after confirming, SMB's without a release, nothing locked, a failed release; mount commands with and without `nolock` | web `locks.test.tsx`, `pages.test.tsx` |
| Links in the file browser: targets, folder links and links leading nowhere listed; listing, downloading, uploading and making folders through links; moving and deleting the links themselves | `httpapi.TestLinksInTheFileBrowser`, web `pages.test.tsx` |
| Snapshots through the API: default schedule, take, list, space on request, browse and download read-only, restore beside and in place, schedule and quota patched apart, locks refuse deleting the snapshot and the volume | `httpapi.TestSnapshots` |
| System store: SMB hashes and user ids (unique, kept when the password goes), NFS networks, grants with share ids, NFS grants; merge copies networks, not SMB passwords | `sqlitesystem.TestConformance` (`systemtest`) |
| Login links: administrators only, once, 10 minutes; work with the provider down | `server.TestLoginLinks`, `TestSSOLoginLinkWhenTheProviderIsDown`, `httpapi.TestLoginLinkRoute`, `tritond.TestLoginLinkCommand` |
| Switching sign-in method ends the other kind of session; import keeps provider links; configuration checks | `server.TestSwitchingSignInEndsSessions`, `TestSSOImportKeepsLinks`, `TestSSOConfigChecks`, `TestSSOStartsWithoutTheProvider`, `tritond.TestOIDCOptions` |
| System store: every record and lookup, errors, all-or-nothing updates, read-only views with a stable snapshot, concurrent sessions, export and merge (identity links, older schemas) | `sqlitesystem.TestConformance` (`systemtest`), `TestDriver` |
| Daemon options (NFS and SMB off, packing on by default), keys, health check, ports in use | `tritond.TestOptions`, `TestKeys`, `TestHealthcheck`, `TestPortsInUse` |
| Speed tracking: windows, history, latency percentiles, failures and throttling counted not timed, cancellations ignored; driver wrapper counters and usage pass-through; token check; API, share and pool metrics | `observability.TestTrackerWindows`, `TestTrackerConcurrent`, `TestBackendMeasured`, `TestSpeedTestsAndForget`, `TestProtect`, `TestAPIAndShareMetrics` |
| Speed test: measures, cleans up, one at a time, kept across restarts, forgotten with the account; performance report; pool, cache, volume and database metrics; administrators only | `server.TestSpeedTest`, `TestPerformanceAndPoolMetrics`, `httpapi.TestSpeedTestAndPerformance` |
| Share metrics: WebDAV and SFTP requests by outcome, file bytes in and out, nothing for requests that find no share | `webdav.TestShareMetrics`, `sftp.TestShareMetrics` |
| `/metrics` needs the token (off without one); pprof and metrics on the debug address; token options | `tritond.TestMetricsEndpoints`, `TestMetricsOptions`, `TestNASEndToEnd` |
| The whole NAS: setup → accounts → pool → volume → users → share → WebDAV and SFTP → restart | `tritond.TestNASEndToEnd` |
| S3 keys (ADR-0032): named, the access key id AWS-shaped and the secret 40 letters and digits, sealed at rest; names checked; looked up for the gateway, last use recorded once a minute; another user's key not theirs to delete; a deleted key, or a deleted user's, refused at once; refused with S3 off. Through the API: the endpoint in the state and on shares, keys by people and administrators, lists without secrets. The store: keys by user and by id, names unique per user, gone with their user, left behind by a merge | `server.TestS3Keys`, `httpapi.TestS3Keys`, `sqlitesystem.TestConformance` (`systemtest` S3Keys) |
| The daemon serving S3: a user's key made by an administrator, buckets, writes read over WebDAV and back, listings, a deleted key refused; the endpoint shown, from options; S3 on at `:9000` by default | `tritond.TestS3EndToEnd`, `TestOptions` |
| The web app's S3: keys made with the secret shown once, listed with their last use, deleted after asking; none with S3 off; *How to connect* with the endpoint, the bucket and the AWS CLI, and the warning for strict bucket names; an administrator managing a user's keys | web `s3.test.tsx` |
| Web app: formatting, routing, API client (CSRF header, errors), setup and sign-in (password or provider), share users' own page, every page's main flow, speed figures and speed tests, NFS networks, SMB and NFS addresses, SMB passwords, snapshots (schedule, list, lock, browsing a snapshot, restoring) | `web/src/*.test.ts(x)` (vitest) |
