# Layer 4 — the server and web application: requirements and design

Layer 4 is how a person runs the NAS: the `tritond` daemon's control plane,
its REST API, and the React web application served from it.

## Requirements

| # | Requirement |
| --- | --- |
| L4-R1 | **First-run setup and sign-in.** The first visit creates the administrator; afterwards every API call needs a session (HttpOnly cookie, bcrypt-hashed passwords). |
| L4-R2 | **Cloud accounts.** Register Google Drive (OAuth sign-in), S3-compatible (AWS, R2, B2, Wasabi, MinIO) and local-folder accounts; test the connection before saving; show capacity, used and free space; set a limit; credentials sealed by Layer 2 at rest. |
| L4-R3 | **Storage pool.** Create a pool from registered accounts; see which redundancy profiles the accounts allow; add accounts later; drain accounts before removal; status (health, usage, degraded blocks, scrubs, snapshots, background work); import an existing pool found in registered accounts. |
| L4-R4 | **Volumes.** Create, set the size limit of, and delete volumes; choose each volume's redundancy; show usage and free space. |
| L4-R5 | **Users and shares.** Create users; create shares (volume + folder) with per-user read-write or read-only access over WebDAV and SFTP; show the addresses and how to connect. |
| L4-R6 | **File browser.** List, upload, download, create folders, rename and delete files in a volume from the browser. |
| L4-R7 | **Recovery.** Download the recovery key (local KEK) after re-entering the password; the pool's metadata snapshots include the control-plane database, sealed. |
| L4-R8 | **One container.** The daemon serves the API, the web application, WebDAV and SFTP; state lives in one data directory volume. |
| L4-R9 | **Sign-in through an OpenID Connect provider** (optional; ADR-0015). Members of one provider group are administrators, with no setup page; everyone else the provider admits sees the shares they can use and makes their own share password; password sign-in to the web application is off; the recovery key needs a fresh sign-in at the provider; a one-time login link printed by `tritond login-link` is the way in when the provider is down. |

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
  a user who is not an administrator gets `403 admin_only`. A recovery key
  request without a fresh enough sign-in gets `403 reauth`.
- **`cmd/tritond`** reads `TD_*` environment variables, creates the KEK file
  on first start, and serves HTTP (or HTTPS with `TD_TLS_CERT`/`TD_TLS_KEY`)
  and SFTP; `tritond healthcheck` serves the image's health check and
  `tritond login-link <administrator>` prints a one-time sign-in link.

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
| Session | `GET /api/state` (includes how people sign in), `POST /api/setup`, `POST /api/login`, `POST /api/logout`, `GET /api/me` |
| Provider sign-in | `GET /api/auth/oidc/start?reauth=1&return=<page>`, `GET /api/auth/oidc/callback`, `GET /api/auth/link?token=` (all redirect back to the web application, with `error=` or `confirmed=1` in the page's query) |
| Own shares | `GET /api/me/shares`, `POST /api/me/share-password` (any signed-in user) |
| Accounts | `GET /api/providers`, `GET/POST /api/accounts`, `POST /api/accounts/test`, `POST /api/accounts/{name}/refresh`, `PATCH/DELETE /api/accounts/{name}`, `POST /api/accounts/google`, `GET /api/oauth/google/callback`, `GET/PUT /api/settings/google` |
| Pool | `GET/POST /api/pool`, `POST /api/pool/accounts`, `POST /api/pool/accounts/{name}/drain`, `DELETE /api/pool/accounts/{name}`, `POST /api/pool/scan`, `POST /api/pool/import`, `POST /api/pool/scrub`, `POST /api/pool/snapshot`, `GET /api/profiles` |
| Volumes | `GET/POST /api/volumes`, `PATCH/DELETE /api/volumes/{name}` |
| Users, shares | `GET/POST /api/users`, `PATCH/DELETE /api/users/{name}`, `GET/POST /api/shares`, `PUT/DELETE /api/shares/{name}` |
| Files | `GET/DELETE /api/files/{volume}?path=`, `GET/PUT /api/files/{volume}/content?path=`, `POST /api/files/{volume}/mkdir`, `POST /api/files/{volume}/move` |
| Recovery | `POST /api/recovery-key` |
| Shares | `/dav/<share>/` (WebDAV), SFTP on its own port |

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
| Without a pool, every pool operation says so | `server.TestNoPoolYet` |
| Pool: create, profiles available by account count, volumes, grow with an open file surviving the swap, drain, refuse draining below need, remove, scrub | `server.TestPoolLifecycle` |
| Restart reopens the pool; a missing placement database is an error | `server.TestRestartReopensPool` |
| Shares: validation, folder created, addresses, grants, updates, deleted users and volumes | `server.TestShares` |
| Import on a new machine restores volumes, files, shares and users; the wrong key is refused cleanly | `server.TestImportPool` |
| Recovery key needs the password again | `server.TestRecoveryKey`, `httpapi.TestNASWorkflow` |
| Scheduled snapshots and purges run | `server.TestMaintenanceSnapshotsAndPurges` |
| API: CSRF header, routing, every endpoint, error statuses | `httpapi.TestCSRFAndRouting`, `TestNASWorkflow`, `TestStatusMapping` |
| Embedded UI, placeholder, security headers | `webui.TestBuiltApplication`, `TestPlaceholderWithoutBuild` |
| Provider sign-in: no setup page; administrators from the group, live; share users; 12-hour sessions; names from the provider, unique, never linked by name | `server.TestSSOAdministratorsComeFromTheGroup`, `TestSSONamesAndLinks`, `httpapi.TestSSOSignIn` |
| Provider sign-in refuses another sign-in's nonce, another client or issuer, expired or forged tokens, wrong codes, reused or stale states, and sign-ins finished in another browser | `server.TestSSORejectsBadAnswers`, `httpapi.TestSSOCallbackChecks` |
| Groups from UserInfo; no groups claim means no administrators | `server.TestSSOGroupsFromUserInfo` |
| With a provider: passwords and role changes off, local share-only users allowed | `server.TestSSOPasswordsAndRolesAreOff` |
| Recovery key needs a fresh sign-in at the provider (`prompt=login`, `auth_time`) | `server.TestSSORecoveryKeyNeedsAFreshSignIn`, `httpapi.TestSSORecoveryKey` |
| Share passwords: made by the person, shown once, replace the old one; own shares only | `server.TestSharePasswords` |
| Login links: administrators only, once, 10 minutes; work with the provider down | `server.TestLoginLinks`, `TestSSOLoginLinkWhenTheProviderIsDown`, `httpapi.TestLoginLinkRoute`, `tritond.TestLoginLinkCommand` |
| Switching sign-in method ends the other kind of session; import keeps provider links; configuration checks | `server.TestSwitchingSignInEndsSessions`, `TestSSOImportKeepsLinks`, `TestSSOConfigChecks`, `TestSSOStartsWithoutTheProvider`, `tritond.TestOIDCOptions` |
| System store: every record and lookup, errors, all-or-nothing updates, read-only views with a stable snapshot, concurrent sessions, export and merge (identity links, older schemas) | `sqlitesystem.TestConformance` (`systemtest`), `TestDriver` |
| Daemon options, keys, health check, ports in use | `tritond.TestOptions`, `TestKeys`, `TestHealthcheck`, `TestPortsInUse` |
| The whole NAS: setup → accounts → pool → volume → users → share → WebDAV and SFTP → restart | `tritond.TestNASEndToEnd` |
| Web app: formatting, routing, API client (CSRF header, errors), setup and sign-in (password or provider), share users' own page, every page's main flow | `web/src/*.test.ts(x)` (vitest) |
