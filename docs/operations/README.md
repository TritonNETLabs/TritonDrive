# Operations

How to run a TritonDrive node. Layer specifications have the detail:
[layer1.md](../architecture/layer1.md), [layer2.md](../architecture/layer2.md),
[layer3.md](../architecture/layer3.md), [layer4.md](../architecture/layer4.md).

## Run it

```bash
docker compose -f deployments/compose.yaml up -d --build
```

Or run a published image from Docker Hub (amd64 and arm64); how images are
built and published is in [releasing.md](releasing.md).

Open `http://localhost:8080`. The first visit creates the administrator,
unless people sign in through an identity provider such as authentik (see
[Sign in with authentik](#sign-in-with-authentik-or-another-openid-connect-provider)).
Configuration is environment variables ([configs/tritond.env.example](../../configs/tritond.env.example));
everything else is set up in the web application and kept in the
`/var/lib/tritondrive` volume.

| Variable | Default | Meaning |
| --- | --- | --- |
| `TD_DATA_DIR` | `/var/lib/tritondrive` | All state |
| `TD_LISTEN` | `:8080` | Web application, API, WebDAV |
| `TD_SFTP_LISTEN` | `:2222` | SFTP, or `off` |
| `TD_SFTP_PUBLIC_PORT` | listening port | SFTP port shown in share addresses |
| `TD_PUBLIC_URL` | none | How people reach the node; needed for Google sign-in and an identity provider |
| `TD_KEK` | key file in the data directory | `local:///path` or `env://VAR` |
| `TD_CACHE_SIZE` | `2GiB` | Local block cache; `0` disables |
| `TD_TLS_CERT`, `TD_TLS_KEY` | none | Serve HTTPS directly |
| `TD_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `TD_DATABASE` | `sqlite` | Database driver for the system records, the namespace and the placements (ADR-0016); SQLite keeps one file each in the data directory |
| `TD_DATABASE_URL` | none | A server database, for drivers that use one (none are built in yet) |
| `TD_OIDC_ISSUER` | none | Sign in through this OpenID Connect provider; turns password sign-in off |
| `TD_OIDC_CLIENT_ID` | none | The provider's client ID for TritonDrive |
| `TD_OIDC_CLIENT_SECRET`, `TD_OIDC_CLIENT_SECRET_FILE` | none | Its client secret, or a file holding it |
| `TD_OIDC_ADMIN_GROUP` | none, required | Members of this provider group are administrators |
| `TD_OIDC_NAME` | `single sign-on` | Shown on the sign-in button, such as `authentik` |
| `TD_OIDC_SCOPES` | `openid profile email` | Scopes to ask for |
| `TD_OIDC_GROUPS_CLAIM` | `groups` | The claim that lists a person's groups |

## Sign in with authentik (or another OpenID Connect provider)

With a provider, people sign in to the web application there, and
TritonDrive takes passwords only for shares (ADR-0015):

- **Administrators** are the members of one group, checked every time they
  sign in. There is no setup page: the first member to sign in is the first
  administrator. Roles are changed in the provider, not here.
- **Everyone else** the provider lets in signs in to *My shares*: the
  shares they can use and how to connect. Who may sign in at all is set in
  the provider (in authentik, the application's bindings).
- **Shares still need a password**, because network drives and SFTP clients
  cannot sign in through a browser. Each person makes their own *share
  password* (on *My shares*, or *Settings* for administrators) and uses it
  with their TritonDrive user name. Administrators can add local share-only
  users for devices such as scanners.
- Sessions last 12 hours; group changes apply at the next sign-in.

### authentik

1. **Group.** *Directory → Groups → Create*: `tritondrive-admins`. Add
   yourself (and anyone else who should manage the NAS).
2. **Application and provider.** *Applications → Applications → Create with
   provider*:
   - Application: name `TritonDrive`, slug `tritondrive`.
   - Provider type: *OAuth2/OpenID Provider*.
   - Authorization flow: the default explicit or implicit consent flow.
   - Client type: *Confidential*. Note the **Client ID** and **Client
     Secret**.
   - Redirect URI: *Strict*, `https://nas.example.com/api/auth/oidc/callback`
     (your `TD_PUBLIC_URL` followed by `/api/auth/oidc/callback`).
   - **Signing key: choose one**, such as *authentik Self-signed
     Certificate*. Without it authentik signs tokens with the client secret,
     which TritonDrive does not accept.
   - Scopes: keep the defaults (`openid`, `email`, `profile`); authentik's
     *profile* scope carries the `groups` claim.
   - Bindings: optionally limit the application to the people or groups who
     should use the NAS.
3. **Issuer.** Open the provider: *OpenID Configuration Issuer* is
   `https://auth.example.com/application/o/tritondrive/`. Copy it exactly,
   with the trailing slash.
4. **TritonDrive.** Set, then restart:

   ```bash
   TD_PUBLIC_URL=https://nas.example.com
   TD_OIDC_ISSUER=https://auth.example.com/application/o/tritondrive/
   TD_OIDC_CLIENT_ID=<client ID>
   TD_OIDC_CLIENT_SECRET=<client secret>     # or TD_OIDC_CLIENT_SECRET_FILE=/run/secrets/oidc
   TD_OIDC_ADMIN_GROUP=tritondrive-admins
   TD_OIDC_NAME=authentik
   ```

5. Open TritonDrive and choose *Sign in with authentik*.

Other providers work the same way: Keycloak needs a *groups* mapper on the
client (set `TD_OIDC_SCOPES` if it lives in its own scope), and the
provider must sign ID tokens with a published key (RS256 or ES256).

### When the provider is down

Shares keep working. To reach the web application, make a one-time login
link where the daemon runs and open it within 10 minutes:

```bash
docker exec tritondrive tritond login-link alice                              # docker run
docker compose -f deployments/compose.yaml exec tritondrive tritond login-link alice   # compose
```

It works for any administrator, with or without a provider, so it also
rescues a forgotten password.

## Setting up the NAS

1. **Cloud accounts** — *Cloud accounts → Add account*.
   - **Google Drive**: first, in *Settings*, enter a Google OAuth client.
     In the Google Cloud console create a project, enable the *Google Drive
     API*, configure the OAuth consent screen (for a personal NAS keep it in
     *Testing* and add your Google accounts as test users), then create an
     *OAuth client ID* of type *Web application* with the redirect URI shown
     in Settings (`<TD_PUBLIC_URL>/api/oauth/google/callback`). Then add each
     Google account by signing in. TritonDrive only sees its own hidden
     application folder (ADR-0014).
   - **S3-compatible**: endpoint, bucket, access key and secret; *Test
     connection* shows whether it works.
   - **Folder**: a directory as the container sees it — mount disks into the
     container (see `deployments/compose.yaml`).
   Each account shows its capacity, used and free space; *Limit* caps what
   the pool may store there.
2. **Storage pool** — choose the accounts and create it. Accounts are failure
   domains: redundancy places copies or parity shards on different ones.
3. **Volumes** — choose redundancy per volume: *Mirror* (2 accounts, like
   RAID 1), *Parity* (3, like RAID 5), *Double parity* (6, like RAID 6) and
   others; set a size limit if wanted.
4. **Shares** — add users, then share a folder of a volume with chosen users
   read-write or read-only. *How to connect* shows the WebDAV address (map a
   network drive) and the SFTP address.

Windows maps WebDAV drives with password sign-in only over HTTPS: put the
node behind a TLS proxy (or set `TD_TLS_CERT`/`TD_TLS_KEY`) and set
`TD_PUBLIC_URL` to the `https://` address.

## Keep the recovery key

Everything — file contents, file names in snapshots, provider credentials —
is sealed with the node's key-encryption key. *Settings → Recovery key*
downloads it after you re-enter your password (or, with an identity
provider, sign in there again). Keep it away from the machine.
Without it a pool cannot be imported anywhere, by anyone.

## Move to a new machine, or recover from a lost one

1. Start a fresh node **with the old key**: `TD_KEK=local:///path/to/recovery.key`.
2. Create an administrator (or sign in through the identity provider), and
   register the pool's accounts under **the same account names** as before.
3. *Storage pool → Look for pools*, then *Import*. The node restores the
   newest metadata snapshot (taken every 15 minutes and at shutdown):
   volumes, files, shares and share users. Changes after that snapshot are
   lost; blocks written after it are cleaned up.

## Day to day

- **Health** is on *Storage pool*: *Healthy*, *Repairing* (some blocks lack
  a copy; the repair worker is restoring them) or *Needs attention* (an
  account is unreachable or full).
- **Checks**: a light check (every shard exists) runs daily and a deep check
  (read and verify everything) monthly; both can be started by hand.
  Problems found are repaired.
- **Grow**: add an account to the pool at any time. More accounts make more
  redundancy profiles available.
- **Retire an account**: *Drain* moves its data to the others (redundancy
  never drops meanwhile); when it shows *Drained*, *Remove* it. The pool
  refuses to drain below what the volumes' profiles need.
- **Space**: deleted files' blocks are kept for at least three snapshot
  intervals (ADR-0013), then deleted.

## Layer procedures in code

- Layer 1: `stack.Create`, `stack.Import`, `Drain`, `Rebalance`, `Migrate`,
  `Status`; watch `LostDirty` in cache stats (non-zero means a write-back
  block was lost: an incident).
- Layer 2: rotate the KEK by adding a new current KEK and keeping the old
  one until `Engine.Rewrap` has re-wrapped every file key; watch
  `RangeFallbacks` and `AuthFailures` (the latter should always be zero).
- Layer 3: `vfs.FS.Reconcile` after an import; `Purge` runs on a schedule.
