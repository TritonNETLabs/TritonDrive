# Operations

How to run a TritonDrive node. Layer specifications have the detail:
[layer1.md](../architecture/layer1.md), [layer2.md](../architecture/layer2.md),
[layer3.md](../architecture/layer3.md), [layer4.md](../architecture/layer4.md).
[providers.md](providers.md) lists the storage services TritonDrive can
use, what each gives free and the limits that matter.

## Run it

```bash
docker compose -f deployments/compose.yaml up -d --build
```

Or run a published image from Docker Hub (amd64 and arm64); how images are
built and published is in [releasing.md](releasing.md).

Open `http://localhost:8080`. The first visit creates the administrator,
then asks how TritonDrive unlocks after a restart ([Security
level](#security-level-unlocking-after-a-restart)), unless people sign in
through an identity provider such as authentik (see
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
| `TD_NFS_LISTEN` | `off` | NFS (NFSv4.2 and 4.1, and NFSv3 with MOUNT, on one port), such as `:2049` ([SMB and NFS shares](#smb-and-nfs-shares)) |
| `TD_NFS_PUBLIC_PORT` | listening port | NFS port shown in share addresses |
| `TD_NFS_LOCKS` | `on` | NFSv3 clients' locks: the lock manager on the NFS port over TCP and UDP, and a port mapper on port 111 ([NFS](#smb-and-nfs-shares)). NFSv4 clients lock in the protocol, whatever this says |
| `TD_NFS_DELEGATIONS` | `on` | NFSv4 read delegations: clients read files again from their own cache without asking, and are told before any protocol changes them ([NFS](#smb-and-nfs-shares)) |
| `TD_NVME_LISTEN` | `off` | Disks over NVMe/TCP, such as `:4420` ([Disks](#disks-nvmetcp)) |
| `TD_NVME_DISCOVERY_LISTEN` | port 8009 on the same host | NVMe/TCP discovery, which lists each machine its disks, or `off` |
| `TD_NVME_ADDRESS` | `TD_NAS_ADDRESS`, else the public URL's host; discovery: the address it was reached at | The address machines connect to disks at; set it to the NAS's own address when Docker maps the ports |
| `TD_NVME_PUBLIC_PORT` | listening port | NVMe/TCP port shown in the connect command and told by discovery |
| `TD_S3_LISTEN` | `:9000` | S3, where shares are buckets ([S3](#s3)), or `off`; HTTPS with `TD_TLS_CERT` |
| `TD_S3_PUBLIC_URL` | `TD_NAS_ADDRESS` or the public URL's host, and the S3 port | The S3 endpoint shown to people, such as `https://s3.nas.example.com` behind a proxy |
| `TD_S3_REGION` | `us-east-1` | The region S3 clients sign for; requests signed for another are refused |
| `TD_S3_DOMAIN` | none | Also serve `<bucket>.<domain>` (virtual-hosted style); each bucket's name needs a DNS entry |
| `TD_SMB` | `off`; `on` in the `-smb` image | SMB shares through Samba; needs the `runtime-smb` image, root, `/dev/fuse` and `CAP_SYS_ADMIN` |
| `TD_SMB_PORT` | `445` | Samba's port; Windows only uses 445 |
| `TD_SMB_RUN_DIR` | `/run/tritondrive` | The shares' mount and Samba's state and password file; keep it on a tmpfs |
| `TD_PUBLIC_URL` | none | How people reach the node; needed for Google and Microsoft sign-in and an identity provider |
| `TD_NAS_ADDRESS` | the public URL's host | The NAS's own address on your network, an IP address or a host name: SFTP, NFS, SMB, S3 and disk addresses are shown with it ([below](#web-app-behind-a-proxy-shares-on-the-nas)). WebDAV stays on the public URL |
| `TD_TRUSTED_PROXIES` | none | Your reverse proxies, as addresses or networks, comma-separated, such as `172.18.0.5`: TritonDrive believes the address they pass in `X-Forwarded-For` ([Wrong passwords](#wrong-passwords)) |
| `TD_KEK` | `kek.key` in the data directory, made on first start | This node's key, which opens its key slots ([below](#recovery-keys-passphrases-and-the-master-key)): `local:///path` or `env://VAR`. Only at the Automatic security level |
| `TD_SECURITY_LEVEL` | none: chosen in the web app | How TritonDrive unlocks after a restart: `automatic`, `network`, `admin` or `recovery` ([Security level](#security-level-unlocking-after-a-restart)). Set here, the web app can't change it |
| `TD_UNLOCK_ALSO` | neither | Who else may unlock it, at `network` and `admin`: `services`, `users`, or both, comma-separated |
| `TD_TANG` | none | Tang servers for `network`: `http://tang.lan#<thumbprint>`, comma-separated |
| `TD_CACHE_SIZE` | `2GiB` | Local block cache; `0` disables |
| `TD_PACK` | `on` | Pack small files together ([below](#small-files)); needs the cache |
| `TD_WRITE_LOG` | `on` | On volumes with faster saves, keep small synced writes in a log on this node's disk, and put them into the file's blocks a second later ([below](#small-files)); needs the cache |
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
| `TD_METRICS_TOKEN`, `TD_METRICS_TOKEN_FILE` | none (metrics off) | Bearer token Prometheus scrapes `/metrics` with, at least 16 characters, or a file holding it ([Speed and monitoring](#speed-and-monitoring)) |
| `TD_DEBUG_LISTEN` | none (off) | Serve Go's profiler and the metrics, without sign-in, on this address, such as `127.0.0.1:6060` |

### Web app behind a proxy, shares on the NAS

A reverse proxy or a Kubernetes ingress usually carries only the web app
and WebDAV. SFTP, NFS, SMB, S3 and disks then go straight to the NAS, on
an address of its own, such as a load balancer's. Tell TritonDrive that
address, so *How to connect* shows it:

```bash
TD_PUBLIC_URL=https://nas.example.com   # the web app and WebDAV, through the proxy
TD_NAS_ADDRESS=192.168.1.10             # everything else
```

Without it, every address uses the public URL's host, which is the proxy.
`TD_S3_PUBLIC_URL` and `TD_NVME_ADDRESS` still win for S3 and disks, if
you set them: to serve disks on a storage network of their own, say.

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
     API*, configure the OAuth consent screen and **publish it** (*In
     production*), then create an *OAuth client ID* of type *Web
     application* with the redirect URI shown in Settings
     (`<TD_PUBLIC_URL>/api/oauth/google/callback`). Then add each Google
     account by signing in. TritonDrive only sees its own hidden
     application folder (ADR-0014).
     - **Why publish:** while the consent screen is in *Testing*, Google
       ends every sign-in after 7 days, and the Drive account is then
       refused until you sign it in again. Published, a sign-in lasts until
       its user removes TritonDrive's access. TritonDrive asks only for its
       application folder, a scope Google counts as non-sensitive, so the
       sign-in should show no unverified-app warning.
     - **Already in Testing:** publish the screen, then sign each Drive
       account in again (its card's menu, *Sign in again*): a sign-in made
       while it was in *Testing* may still end after 7 days.
     - **Google Workspace:** an *Internal* consent screen, for your
       organisation's accounts only, has no 7-day limit either.
   - **OneDrive** (personal Microsoft accounts): first, in *Settings*, under
     *OneDrive sign-in*, enter a Microsoft app (ADR-0053). To make one:
     1. Sign in to the Microsoft Entra admin center (entra.microsoft.com).
        You need a directory to register the app in; a free Azure account
        has one.
     2. *App registrations → New registration*. The name is up to you:
        OneDrive names TritonDrive's folder after it. *Supported account
        types*: *Personal Microsoft accounts only*. *Redirect URI*: platform
        *Web*, the address Settings shows
        (`<TD_PUBLIC_URL>/api/oauth/microsoft/callback`). Microsoft takes
        `http://` only for `localhost`; anywhere else use `https://`.
     3. *Certificates & secrets → New client secret*. Choose how long it
        lasts: 24 months at most. Copy its *Value*, not its *Secret ID*.
        Microsoft shows the value only once.
     4. In TritonDrive's Settings, enter the *Application (client) ID*
        from the app's *Overview*, the secret's value, and the date it
        expires.

     Then add each account by signing in with its Microsoft account.
     TritonDrive asks only for its own folder. The account's owner sees it
     in their OneDrive as *Apps → (the app's name)*: ask them not to move or
     delete it. TritonDrive cannot see their other files.
     - **The secret expires.** 14 days before, an alert says so. Make a new
       secret in the same place and enter it in Settings. Every OneDrive
       account takes it at once, with no new sign-in. Once the old one has
       expired, OneDrive accounts stop until you do.
     - **Microsoft 365 Family** gives each of its six people 1 TB. Each
       account is a failure domain of its own, but all six hang on one
       payment. If the plan lapses, all six drop to 5 GB at once: each is
       then full, and takes no new data. Keep enough other accounts in the
       pool for the volumes' protection without them, or renew in time.
       Microsoft says it may delete the files of an account that stays
       over its space for months.
     - The space is shared with the account's Outlook.com mail.
   - **S3-compatible**: endpoint, bucket, access key and secret, and the
     most the pool may store in the bucket: S3 cannot say how much a bucket
     holds. *Test connection* shows whether it works. Some services keep
     or bill deleted objects: Backblaze B2 keeps older versions and Google
     Cloud Storage keeps deleted objects 7 days unless the bucket says
     otherwise. See [Setting up an S3 service](providers.md#setting-up-an-s3-service).
   - **Folder**: a directory as the container sees it — mount disks into the
     container (see `deployments/compose.yaml`).
   Each account shows its capacity, used and free space. For Google Drive,
   OneDrive and folders the pool may use **all the space the account has
   free**, less 2% (at least 1 GB) kept for its owner, or **up to a size**
   you set; change it later under the account's *Limits*. An account that reports no size --
   S3, or a Google account with unlimited storage, which TritonDrive asks
   about right after the sign-in -- needs a size, and joins the pool only
   with one (ADR-0038). A Google Workspace account reports its whole
   organisation's storage: give it a size too.
2. **Storage pool** — choose the accounts and create it. Accounts are failure
   domains: redundancy places copies or parity shards on different ones.
   The pool's name is only a label, shown on the page and when importing
   the pool: shares, their addresses and S3 buckets go by their own names.
   To change it, *More pool actions → Rename*. A majority of the pool's
   accounts must take the new name, or it keeps the old one; the others
   catch up at the next metadata snapshot. The API is `PATCH /api/pool`
   with `name`.
3. **Volumes** — choose redundancy per volume: *Mirror* (2 accounts, like
   RAID 1), *Parity* (3, like RAID 5), *Double parity* (6, like RAID 6) and
   others; set a size limit if wanted. You can change the redundancy and
   the name later ([Changing a volume](#changing-a-volume)).
4. **Shares** — add users ([Users](#users)), then share a folder of a volume
   with chosen users read-write or read-only. *How to connect* shows the WebDAV address (map a
   network drive), the SFTP address, and the SMB and NFS addresses when
   those are on.

Windows maps WebDAV drives with password sign-in only over HTTPS: put the
node behind a TLS proxy (or set `TD_TLS_CERT`/`TD_TLS_KEY`) and set
`TD_PUBLIC_URL` to the `https://` address. SMB has no such limit.

**All shares in one place.** `https://nas.example.com/dav/` lists each
person's shares as folders (ADR-0064). Map it once as a network drive, and
every share they can use is in it, new ones too. *Shares* and *My shares*
show it under *All shares in one place*. Nothing can be made or changed at
that top level itself; inside a share, the share's access applies.

**Files over 50 MB on Windows.** A Windows WebDAV drive refuses files over
about 50 MB unless told otherwise. This raises the limit to 4 GB, Windows'
most. Run it in an administrator PowerShell, then restart the WebClient
service (or the computer):

```powershell
Set-ItemProperty -Path 'HKLM:\SYSTEM\CurrentControlSet\Services\WebClient\Parameters' -Name FileSizeLimitInBytes -Value 4294967295
Restart-Service WebClient
```

For files over 4 GB, use SFTP or SMB.

## Users

Everyone you add under *Users* signs in to the web app with their user
name and password (ADR-0051). Service accounts have no password, so they
don't.

- **Administrators** manage the NAS. They see every page.
- **Everyone else** sees *My shares*: the shares they can use, and how to
  connect to each.
  - **Browse** opens a share's files in the browser. They can download,
    and where the share lets them write, upload, make folders, rename and
    delete. A read-only share says *Read only* and lets them only read.
    What they delete goes to the share's trash
    ([the file browser](#the-file-browser)).
  - They see only what is inside the share. Permissions on files and
    folders apply to them, as over WebDAV or SFTP. What they make is
    theirs.
  - A share on a locked private volume says so. *Open* opens it with their
    password. Signing in with their password opens it too.
  - Versions, restores, owners and permissions are for administrators.
- **Changing a password.** Anyone changes their own under *Settings →
  Password*: the current password, then the new one twice.
  - The browser they use stays signed in. Their other browsers are signed
    out.
  - The new password works at once over WebDAV and SFTP. The old one stops
    working there. With a [second sign-in step](#a-second-sign-in-step),
    WebDAV and SFTP take app passwords instead, which don't change.
  - Their private volumes open with the new password, even ones locked at
    the time.
- **A forgotten password.** An administrator sets a new one from the users
  list. That signs the person out everywhere. Their private volumes that
  are locked open with the new password only after someone else opens
  them once.
- **With an identity provider** nothing here changes. People sign in at the
  provider, and change their password there.

### Wrong passwords

Someone guessing passwords is refused for a while (ADR-0057). This
covers the web app, unlocking after a restart, WebDAV, SFTP and opening
a private volume.

- **From one address.** After 10 different wrong passwords within 15
  minutes, TritonDrive refuses that address for an hour, even with the
  right password. Each new password tried meanwhile starts the hour
  again.
- **For one account.** After 10 different wrong passwords for an account
  from places it doesn't know, it refuses new places for 15 minutes. A
  place it knows is an address it signed in from in the last 30 days, or
  a browser that signed in before. So its owner still signs in at home,
  or on their own laptop anywhere.
- **The same wrong password again doesn't count.** A phone still trying
  an old password doesn't block your home.
- **What people see.** The web app says to try again in so many
  minutes. WebDAV clients get "too many requests" (429). SFTP clients
  are refused as for a wrong password.
- **Not covered.** SMB passwords and S3 keys are long and random, so
  they can't be guessed. NFS has no passwords.

Administrators see it in *Settings → Sign-in protection*: the blocked
addresses, the accounts refusing new places, and the latest wrong
passwords. *Unblock* and *Lift* end each at once. A restart clears them
all. You also get an alert, "Someone is guessing passwords".

If you're refused yourself, wait, or ask another administrator. A
one-time login link made on the node is never refused ([When the
provider is down](#when-the-provider-is-down) shows how).

**Behind a reverse proxy,** every request comes from the proxy's
address. Set `TD_TRUSTED_PROXIES` to the proxy, so TritonDrive takes
people's addresses from the `X-Forwarded-For` header it adds. Without
it, 10 wrong passwords from anyone block everyone, and *Settings* warns
of a proxy it doesn't trust. List only the proxies. Anyone at a trusted
address can claim to be anyone.

- **Caddy and Traefik** add `X-Forwarded-For` already. **nginx** needs
  `proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;`.
- **In Docker,** the proxy's address is on the network both containers
  share: `docker inspect <proxy>` shows it. Give the proxy a fixed
  address, or trust that network if nothing else is on it.
- **Cloudflare Tunnel:** trust the `cloudflared` container. Cloudflare
  passes the visitor's address in `X-Forwarded-For`.

### Where you're signed in

*Settings → Where you're signed in* lists each browser you're signed in
on: which browser, from where, when you signed in and last used it.

- **Sign out** next to one ends it at once.
- **Sign out everywhere else** ends all but this one.
- Apps that use your shares (WebDAV, SFTP) sign in with your password
  or an [app password](#app-passwords), not here. Change your password,
  or delete the app password, to stop them.
- An administrator signs someone out everywhere from the users list:
  *Sign out everywhere* in their menu.

### A second sign-in step

Anyone who signs in with a password can add a second step (ADR-0058).
Then signing in asks for the password, then a 6-digit code from an
authenticator app on their phone: Google Authenticator, Microsoft
Authenticator, 1Password, or any other.

- **Turning it on.** *Settings → Second sign-in step → Turn on*. Type
  your password, scan the QR code with the app (or type in the key under
  it), and type the code the app shows.
  - Your other browsers are signed out.
  - You get 10 recovery codes. Save them away from your phone: download
    them, or write them down. Each signs you in once instead of a code.
    They aren't shown again.
  - Over WebDAV and SFTP your password stops working. Make an [app
    password](#app-passwords) for each app first.
- **Signing in.** The password, then the code. A recovery code works
  instead of the code. After 5 wrong codes, or 5 minutes, the password
  is asked again. Wrong codes count as [wrong
  passwords](#wrong-passwords).
- **Running out of recovery codes.** Settings shows how many are left.
  *New recovery codes*, with your password, replaces them all.
- **Turning it off.** *Turn off*, with your password.
- **After a restart** at the Administrator level, the password unlocks
  TritonDrive, as before. Then the code is asked, to sign in.
- **A lost phone and lost codes.** An administrator turns the step off:
  *Turn off second step* in the person's menu under *Users*, with the
  administrator's own password. The person signs in with their password
  and can add the app again.
- **An administrator who lost theirs** signs in with a one-time login
  link made on the node, which skips the step ([When the provider is
  down](#when-the-provider-is-down) shows how). Then they turn it off
  and on again with a new phone.
- **Requiring it.** Under *Settings → Second sign-in step*, *Who must
  use a second step*: *Nobody*, *Administrators* or *Everyone*, with
  your password.
  - Someone who must and has none adds it the next time they sign in,
    right after their password.
  - They can't turn it off while it is required.
  - Browsers signed in already stay signed in.
- **The clock.** Codes depend on the time. If every code is refused,
  check that the node's clock is right (NTP on the host).
- **With an identity provider** this isn't offered: set up a second step
  at the provider.
- **Moving to a new machine** leaves second steps and app passwords
  behind. People add their app and make app passwords again.

### App passwords

WebDAV and SFTP apps can't ask for a code. They sign in with an app
password instead: a long random one you make for each app or device.

- **Making one.** *Settings → App passwords*: name it for the app or
  device ("phone", "laptop drive"), then *Make an app password*. Copy
  it into the app with your user name. It isn't shown again.
- **The list** shows when and from where each was last used.
- **Delete** stops it at once. Do it for a lost or old device.
- **Where they work.** WebDAV and SFTP only. Not the web app.
  - Without a second step your own password works there too. With one,
    only app passwords do.
  - They don't open a locked private volume. Open it in the web app
    with your password first.
- **SMB, S3 and NFS** are unchanged. SMB has its own password, S3 its
  keys, and NFS has no passwords.

## SMB and NFS shares

SMB (Windows and Mac network drives) and NFS (Linux and Unix mounts) are off
by default; ADR-0020 explains how they work and why.

**Run the image with Samba** — tags ending in `-smb`, or from source:

```bash
docker compose -f deployments/compose.yaml -f deployments/compose.smb.yaml up -d --build
```

`compose.smb.yaml` switches to the `runtime-smb` image and gives it what
Samba over FUSE needs: `/dev/fuse`, `CAP_SYS_ADMIN`, AppArmor unconfined,
and a tmpfs at `/run/tritondrive`. It runs as root, unlike the default
image, and is about 310 MB (81 MB to download). It publishes SMB on 445,
NFS on 2049 (TCP and UDP) and the port mapper on 111 (TCP and UDP), and
sets `TD_SMB=on` and `TD_NFS_LISTEN=:2049`. For NFS alone, the default
image is enough: set `TD_NFS_LISTEN` and publish the same ports.

**SMB.**

- **Passwords.** Each person needs an SMB password, separate from their
  other passwords: *My shares* or *Settings → SMB password* makes one for
  yourself, and *Shares → Users → Make an SMB password* makes one for
  someone else (a share-only user, say). It is random and shown once; a new
  one, or removing it, disconnects that person's SMB sessions.
- **Access changes.** Taking access away, or making it read-only, applies
  at once. Making it read-write disconnects that person's SMB sessions:
  Samba keeps a connection that opened read-only that way. Windows and
  Macs reconnect by themselves with the new access; a copy running at
  that moment stops.
- **Connecting.**
  - Windows: `\\nas\share` in *Map network drive*.
  - macOS: `smb://nas/share` in *Connect to Server*.
  - Linux: `mount -t cifs //nas/share /mnt -o username=you,seal`.
- **Security.** Connections are SMB3 and always encrypted.
- **Port.** Windows only connects to port 445, so the container needs the
  host's port 445. That's fine on a Linux NAS; Windows and macOS hosts use
  445 for their own sharing.

**NFS.**

- **Access by network.** There are no passwords: *Edit share → NFS clients*
  lists the networks (or single addresses) that may mount the share,
  read-only or read-write, and the user the network's clients act as
  (*As nobody* by default). The most specific match decides. Permissions
  are checked for that user, whatever user ids the clients send, and what
  they make is that user's.
- **Security.** Anyone on a listed network can use the share, and nothing is
  encrypted: list only your own network or VPN.
- **Mounting.** Linux mounts over NFSv4.2 (ADR-0031), which needs only the
  NFS port and carries locks, extended attributes and ACLs:

  ```bash
  sudo mount -t nfs -o vers=4.2,port=2049 nas:/share /mnt/share
  ```

  `vers=4.1` works too, without extended attributes. Mounting `nas:/`
  shows every share the computer's network may use. macOS, and systems
  without NFSv4.2, mount over NFSv3, with the port given for both NFS and
  MOUNT:

  ```bash
  sudo mount -t nfs -o vers=3,proto=tcp,port=2049,mountport=2049 nas:/share /mnt/share
  ```

  On macOS use `-o vers=3,tcp,port=2049,mountport=2049`. Windows' NFS
  client speaks NFSv3 only and is untested; use SMB there.
- **Locks.** NFS clients' locks hold against every other protocol, and
  against each other whichever NFS version they use, and outlive a restart
  of tritond.
  - NFSv4 clients lock in the protocol, on the NFS port. After a restart,
    clients that held locks have up to 90 seconds to take them back, and
    the wait ends as soon as each has; with none, there is no wait. A
    client silent for 90 seconds loses its locks.
  - NFSv3 clients lock through tritond's lock manager on the NFS port and a
    port mapper on port 111, where they find it (ADR-0030). Publish 111 and
    2049 over both TCP and UDP. If port 111 is taken on the host (by its
    own rpcbind, say), tritond logs it and carries on without NFSv3 locks;
    NFSv3 clients then mount with `nolock` (`nolocks` on macOS), and *How
    to connect* says so. `TD_NFS_LOCKS=off` turns NFSv3 locks off.
  - An NFSv4 client waiting for a lock is told when it may be free, and
    takes it at once instead of asking again up to 30 s later.
- **Caching over NFSv4** (ADR-0043). A client opening a file only to read
  gets a read delegation: it reads the file again from its own cache,
  without asking. Before any protocol changes the file, TritonDrive calls
  the delegation back and waits for it, a few milliseconds; a client that
  doesn't answer within 5 s loses it, and the change goes ahead. A file
  changed is not delegated again for a minute. `TD_NFS_DELEGATIONS=off`
  turns them off: clients then check with the server each time they open
  a file, as over NFSv3.
- **ACLs.** Over NFSv4, `nfs4_getfacl` and `nfs4_setfacl` (package
  nfs4-acl-tools) read and set the same permissions as SMB and the web app,
  users and groups by id. A file without permissions shows its mode as
  one.

**What they don't do.**

- **ACLs over NFSv3.** NFSv3 clients see owners and modes, not ACLs
  (NFSv3 has none); ACCESS answers from the ACLs, so `ls -l` and `test -w`
  tell the truth. See *Owners and permissions*.
- **NFS share reservations.** The DOS share modes an NFSv3 client can ask
  for are granted, not kept. NFSv4 clients' bind each other, not other
  protocols.
- **NFSv4 write and directory delegations.** Clients get read
  delegations only. Kerberos, and so encryption, isn't offered.
- **Pool import.** SMB passwords aren't carried over by a pool import; make
  new ones.
- **Switching back to the default image.** The default image runs as user
  65532 and the SMB image as root. Hand the data volume back first:

  ```bash
  docker run --rm -v tritondrive_data:/d alpine chown -R 65532:65532 /d
  ```

## S3

Shares are also S3 buckets (ADR-0032), for backup software, rclone, the
AWS CLI and anything else written against S3. S3 is on by default, at port
9000 (`TD_S3_LISTEN`); nobody can use it until they have a key.

**Keys.** S3 tools sign every request with a secret the server has to hold
whole, so they can't use passwords. Each person makes an access key for
each tool or computer on their *My shares* or *Settings* page; the secret
is shown once. An administrator can make keys for anyone from the users
list (*S3 access keys*). Deleting a key stops it at once. A key acts as its
user: the same shares, read-only where the share is, and the same
permissions inside them.

**Connecting.** *How to connect* on a share gives the endpoint and the
bucket, which is the share's name. Use path-style addressing:

```bash
aws configure set default.s3.addressing_style path
aws --endpoint-url https://nas.example.com:9000 s3 ls s3://photos/
```

In rclone, choose *Amazon S3 compliant*, provider *Other*, the endpoint,
and the key; the region is `us-east-1` unless `TD_S3_REGION` says
otherwise. Share names with capitals or underscores work with most tools;
the few that check bucket names strictly refuse them, and *How to connect*
says so.

**HTTPS.** With `TD_TLS_CERT` and `TD_TLS_KEY`, S3 is served over HTTPS
too. Behind a reverse proxy or a Kubernetes ingress that ends TLS, route a
host name of its own to port 9000 -- S3 wants buckets at the root of the
path -- and set `TD_S3_PUBLIC_URL` to it.

**How objects are kept.** An object is a file: `photos/2026/a.jpg` in the
share's folder `photos/2026`, readable over every protocol, and a file
saved over SMB is an object. Uploads are written aside and put in place
whole, so nobody sees half a file. A key ending in `/` is a folder; a key a
file system can't hold -- `a` beside a folder `a`, or with empty parts --
is refused. Folders an object deletion leaves empty go, as S3 tools
expect. Snapshots are under `.tritondrive-snapshots/`, read-only.

**Buckets made with S3 tools.** Tools such as `aws s3 mb`, `rclone mkdir`
and many backup programs make their own bucket. To let them:

1. In *Settings → S3 buckets*, choose a volume and a folder. Each new
   bucket is a new folder there. Choose a volume with a quota: a bucket
   can fill its volume.
2. On the *Shares* page, open a user's menu and choose *Let make buckets
   over S3*. Administrators can always make buckets.

A new bucket is a share open only to the person who made it; the *Shares*
page says who made it, and you can change it like any share. Bucket names
follow S3's strict rules: 3 to 63 lowercase letters, digits, dots and
hyphens. A name that is already a share, or a folder that is already
there, is refused. The person who made a bucket, or an administrator, can
delete it once it is empty; its folder goes with it unless another share
uses it.

**Tags and CORS.** Objects can have up to 10 tags and buckets up to 50.
An object's tags are kept with its file and stay when the file is changed
over another protocol; uploading it again over S3 replaces them. Only
people who can write to a share can read or change tags. A bucket's CORS
rules let a web page on another site use it from the browser. The person
who made a bucket, or an administrator, can change its tags and CORS
rules.

**Versions.** The person who made a bucket, or an administrator, can turn
on its versioning with an S3 tool (`aws s3api put-bucket-versioning`).
From then on, when an S3 tool writes over an object or deletes it, the
earlier version is kept. Tools can list the versions, read them, copy
them back, and delete them for good. Keeping a version uploads nothing:
it shares its data with the object it was. It still counts towards the
volume's size limit until it is deleted. Versioning can be paused
(*suspended*); the versions kept stay. A bucket with versions left can't
be deleted. The *Shares* page shows which shares keep versions.

Only changes made over S3 keep versions. A file changed over SMB, NFS,
WebDAV, SFTP or the web app changes in place, as before; snapshots keep
earlier states of those.

**Object Lock.** Backup programs use it so that nobody can change or
delete a backup before its time. A bucket made with Object Lock
(`aws s3api create-bucket --object-lock-enabled-for-bucket`) has it, and
versioning on. The person who made a bucket, or an administrator, can
also turn it on later for a bucket that keeps versions. It can't be
turned off. S3 tools then lock files, for a time or until they release
them (a *legal hold*). A bucket can lock every new file for a set time.

A locked file can be read everywhere, but nobody can change, rename or
delete it: not over S3, SMB, NFS, WebDAV or SFTP, not in the web app, and
not by restoring a snapshot over it. S3 tools can still write over its
name or delete it: the locked version is kept. Locks come in two modes:

- *Governance*: an administrator can lift the locks of a bucket's files
  on the *Shares* page: open the bucket's menu and choose *Lift
  governance locks*. Legal holds stay.
- *Compliance*: nobody can lift it, not even an administrator. A share
  holding such files can't be deleted or moved to another folder, and
  their volume can't be deleted, until the last lock ends.

Copies of a locked file aren't locked. Locks don't stop someone who has
the storage accounts' keys or this machine's disk. They end by this
machine's clock: keep it right.

**Lifecycle rules.** S3 tools use them to clear out old data on their
own. The person who made a bucket, or an administrator, sets them with
an S3 tool (`aws s3api put-bucket-lifecycle-configuration`). A rule can:

- delete files some days after they were last written, or from a date;
- delete earlier versions some days after they were replaced, keeping
  the newest few;
- delete a delete marker once it is all that is left of a file;
- clear uploads that never finished.

A rule can pick files by the start of their name, a tag or their size.
This machine applies the rules when it starts and then once a day. They
act on every file in the share, whoever wrote it and however: a rule for
files older than 30 days also deletes files written over SMB 30 days
ago. Locked files are left until their lock ends. Rules that move files
to cheaper storage are refused: everything stays where it is. The
*Shares* page shows which buckets have rules, and the audit log shows
what each day's run deleted.

**Bucket policies.** S3 tools use them to narrow what a bucket allows:
no deletes, only from one network, only over HTTPS. The person who made a
bucket, or an administrator, sets one with an S3 tool
(`aws s3api put-bucket-policy`). A policy names users as
`arn:aws:iam::tritondrive:user/alice`, and everyone as `"*"`.

A policy can only take away. It can't let in someone the share doesn't,
or let someone who only reads write; give them the share for that. The
person who made the bucket, and administrators, can always change or
remove its policy.

**Public buckets.** A policy can let anyone read a bucket without a key,
for a web site's images or a download folder. That only works after you
turn on *Let a bucket be read by anyone, without a key* in
*Settings → S3 buckets*. It's off at first. Then:

- Only reading can be public. A policy that lets everyone write is
  refused.
- Reads without a key get the access of the person who set the policy.
- Anyone who can reach this machine's S3 port can read what the policy
  allows. The *Shares* page shows which buckets are public.
- Turning it off stops every read without a key at once. The policies
  stay, and work again when it's turned back on.

**What it doesn't do.** ACLs. Multipart
uploads are written twice -- the parts, then the object -- and unfinished
ones are cleared after 7 days. Keys aren't carried over by a pool import;
make new ones.

## Disks (NVMe/TCP)

A disk is a block device that one machine formats and mounts as its own,
as if it were inside it: for a database that won't run on a share, a
host's virtual machines, or Docker's storage. TritonDrive keeps it in a
volume, protected and encrypted like files. Linux connects to it over
NVMe/TCP, which its kernel has built in (ADR-0056).

**Turn it on.** Disks are off by default. Set `TD_NVME_LISTEN=:4420`
and publish port 4420, and 8009 for discovery:

```yaml
services:
  tritondrive:
    environment:
      TD_NVME_LISTEN: ":4420"
      TD_NVME_ADDRESS: 192.168.1.10   # this NAS's address on your network
    ports:
      - "4420:4420"
      - "8009:8009"
```

In Docker with published ports, TritonDrive only sees its container's
own address, so set `TD_NVME_ADDRESS` to the NAS's: discovery tells it
to machines, and *How to connect* shows it. Without it, disks use
`TD_NAS_ADDRESS`, else the public URL's host name.

**Security.** There are no passwords, and nothing is encrypted on the
way. A disk is reached by machine: its NVMe name (host NQN) and its
address. The NVMe name is no secret. Serve disks only on your own
network or VPN, and list single addresses where you can.

**Make a disk.** *Disks → Make a disk*: a name, the volume, the size,
and the machines that may use it. The size can't change later. A disk
takes no space until it is written to, and gives space back when the
machine trims what it deleted: most Linux systems do that weekly
(`fstrim.timer`).

**Machines.** Each line is a machine's NVMe name and its address or
network. On the machine, `cat /etc/nvme/hostnqn` shows its name
(installing nvme-cli makes one). Leave the name empty to let any machine
on that network in. A disk is one machine's at a time: another is
refused while it is connected. Taking a machine off the list disconnects
it at once.

**Connect from Linux.** *How to connect* on the disk gives the command:

```bash
sudo apt install nvme-cli        # or: sudo dnf install nvme-cli
sudo modprobe nvme-tcp
sudo nvme connect -t tcp -a 192.168.1.10 -s 4420 -n nqn.2014-08.org.nvmexpress:uuid:...
lsblk                            # the disk shows as /dev/nvme1n1, or so
sudo mkfs.ext4 /dev/nvme1n1      # the first time only
sudo mount /dev/nvme1n1 /mnt/disk
```

`sudo nvme disconnect -n <the disk's NQN>` disconnects it; unmount it
first. To connect at every start, list TritonDrive in
`/etc/nvme/discovery.conf` (`-t tcp -a 192.168.1.10 -s 8009`), enable
`nvmf-autoconnect.service`, and mount the disk with `_netdev` in
`/etc/fstab`.

**While TritonDrive restarts**, Linux keeps trying to reconnect, every 10
seconds, and holds the machine's reads and writes until it does. After
10 minutes it gives up and the file system on the disk sees errors;
`nvme connect --ctrl-loss-tmo=-1` makes it wait for good. Writes the
machine had flushed are kept. A crash loses only what it hadn't flushed,
as a power cut does to a real disk. A flush returns once it is in your
accounts, unless the disk's volume has *Faster saves* ([How it
saves](#how-it-saves)). Turn them on for a disk that holds a database or
a busy file system. Connect from the machine itself, not
from inside a container: Linux reconnects from the machine's own
network, so a container's connection doesn't come back by itself.

**Private volumes.** A disk in a private volume opens only while the
volume is open. Locking the volume disconnects the machine using a disk
in it, after writing what the disk holds. The machine waits and keeps
trying, as through a restart, until someone opens the volume.

**Deleting.** A disk in use isn't deleted: disconnect it on the machine
first. A volume with disks in it isn't deleted until they are.

**Snapshots** of the volume keep its disks as they were. There is no way
yet to restore a disk from one.

**What it doesn't do.** Only Linux's client is tested; VMware ESXi isn't
supported. Disks don't grow, shrink or get renamed. Two machines can't
share one, so cluster file systems can't use them. No TLS or NVMe
sign-in.

## Links and file attributes

Symbolic links, hard links and extended attributes are kept, and
snapshots, restores and pool imports keep them too (ADR-0024, ADR-0025).

| | Symbolic links | Hard links | Extended attributes |
| --- | --- | --- | --- |
| SMB | Followed, inside the share only. Windows and Mac clients can't make them | Windows makes them (`fsutil hardlink create`); link counts show | Windows' hidden, read-only and system flags, alternate data streams, Mac Finder info |
| NFS | Made, read and followed by the client | `ln`; link counts show | Over NFSv4.2: `getfattr`, `setfattr`, `cp -a`, `rsync -X`. Not in NFSv3 or 4.1 |
| SFTP | `ln -s`, `readlink`; files and folders open through them | `ln` in OpenSSH's `sftp` | Not in SFTP |
| WebDAV | Followed, inside the share only; one that leads nowhere isn't listed | Each name is a file | No |
| Web app | Shown with their target; a link to a folder opens it, to a file downloads it | Each name is a file; it says how many names a file has | Not shown |

- **Hard links** are one file under several names, in one share. It counts
  once towards the volume's size limit and is deleted with its last name.
  Folders can't have them. A restore brings back the names of a file that
  are inside what it restores, as one file.

- **Inside the share only.** A link is followed only if it's relative and
  stays inside the share's folder. `../other-share/file` and `/home/me/file`
  are kept and shown, but lead nowhere: an absolute path means a path on
  whichever machine made the link. NFS clients follow links on their own
  side, as with any NFS server.
- **Macs over SMB** write no `._` files for their metadata: Finder info and
  tags are attributes. A resource fork, which few files still have, goes in
  a `._` file beside its file, as Samba does by default. Macs don't see it
  over SMB; NFS, SFTP, WebDAV and the web app do.
- **Windows over SMB** keeps hidden and read-only flags and streams such as
  the "downloaded from the internet" mark. Like any Samba server, creating
  a stream on a file resets its flags to those the stream was created
  with.
- **Limits.** Only `user.*` attributes are kept, up to 64 KiB for each file
  or folder, names and values together. They count towards no quota.
- After restoring a file over itself in the web app, SMB clients may get an
  error opening it for about a second.

## Files open over several protocols

A file locked over one protocol is locked for all of them (ADR-0028). When
Word or Excel opens a file over SMB, or an Office app over WebDAV, someone
saving it over another protocol is refused rather than overwriting it.

- **What a lock refuses.** A range locked exclusively over SMB can't be read
  or written over WebDAV, SFTP, NFS or the web app; a shared lock or a
  WebDAV lock stops writes only. A locked file can't be renamed or deleted
  over another protocol, nor a folder it's in.
- **What people see.** WebDAV clients get *423 Locked*; SFTP and NFS
  clients *permission denied*; the web app says the file is *in use*; SMB
  clients a lock conflict or *access denied*.
- **Within one protocol** that protocol decides, as it always has: Samba
  among SMB clients, the WebDAV server among WebDAV clients, tritond's lock
  manager among NFS clients.
- **Locks outlive a restart.** WebDAV and NFS clients' locks are saved and
  held again when tritond starts (ADR-0030); NFSv4 clients take theirs
  back (ADR-0031). SMB locks are Samba's: a
  restart restarts Samba, and Office reopens its files as usual.
- **Who has what locked.** *Shares → Files in use* lists every lock, over
  every protocol: the file, who holds it, the kind of lock and since when.
  *Release* frees a file a WebDAV or NFS client left locked -- a laptop
  that went away, say. Its client isn't told, so release a lock only when
  its client is gone. An SMB client's locks go when it closes the file.
- **Changes show at once over SMB, and Explorer refreshes.** A file
  changed, made, renamed or deleted over another protocol shows its new
  state straight away, and Explorer windows showing the folder update by
  themselves.
- **SMB client caching.** Windows, macOS and Linux keep a file's content
  cached while they have it open -- Linux a second longer -- and may show
  the old content of a file changed over another protocol until they open
  it again. *Edited over SMB and other protocols at once*, in a share's
  settings, stops that: SMB clients cache nothing from the share, so they
  always see the latest content, and SMB is slower on it. New shares start
  with it ticked (ADR-0036); untick it for a share people edit over SMB
  alone. Shares made before keep their setting.

## Owners and permissions

Every file and folder can have an owner, a group and permissions -- an ACL,
as Windows' Security tab shows it (ADR-0026). Until someone sets them,
everyone with access to the share may do anything, as before.

- **Where to set them.** Over SMB, in Windows: right-click → *Properties →
  Security*, for anyone allowed to change permissions. In the web app:
  *Files*, the entry's menu → *Permissions*, where administrators also
  change owners and groups, and can replace the permissions of everything
  inside a folder.
- **Groups.** *Shares → Groups*: permissions can name a group instead of
  each member. Over SMB, a change of members applies at the member's next
  connection.
- **Share access stays the outer limit.** A read-only share stays read-only
  whatever the permissions say; permissions can only narrow what a share
  gives.
- **Inheritance.** New files and folders take what their folder passes on,
  when they are made. Changing a folder's permissions changes what is made
  from then on; choose *Replace the permissions of everything inside* (or
  Windows' *Replace all child object permission entries*) to change what
  is already there.
- **Owners.** Whoever makes a file owns it. The owner can always change its
  permissions. Someone allowed to *take ownership* can make a file theirs,
  nobody else's; administrators set any owner in the web app.
- **The web app** acts as the server: an administrator is never locked
  out, and can always put permissions right.
- **NFS and SFTP** show owners by id, and a mode worked out from the
  permissions; `chmod` on a file with permissions changes nothing (`cp -p`
  and `rsync -a` keep working). NFS clients act as the user their network
  names. Over NFSv4 they read and set the permissions themselves
  (`nfs4_getfacl`, `nfs4_setfacl`). WebDAV is held to permissions but
  cannot change them.
- **Deleted users and groups** stay in permissions as unknown ids, which
  grant nobody: ids are never given out again.
- **Pool import** brings users' and groups' ids with them, so the files
  stay theirs. A user or group made on the new node before the import with
  an id the pool uses is given a new one.
- **Names over SMB.** Windows shows names in the Security tab and finds
  users and groups by name through Samba's name service, which tritond
  runs (ADR-0027). Samba names a user `TRITONDRIVE\td-<name>` and a group
  `Unix Group\tdg-<name>`, and finds them by those names. Should the name
  service not be running, Windows shows SIDs until it is (tritond logs
  `rpcd_lsad is not running` and keeps trying), and the web app still
  sets permissions by name.

## Changing a volume

A volume's card menu changes it after it's made (ADR-0052).

### Change protection

*Change protection* lists the same choices as *Create volume*, each with
how many account losses it survives. Choices the pool can't give are
greyed out: Parity needs three accounts, for example.

- **New files get the new protection at once.**
- **Files already there move in the background.** TritonDrive stores each
  block again under the new protection. The card shows "Moving to Mirror:
  2.1 of 5.3 GB". Until the move ends, the card counts the account losses
  the weaker of the two survives.
- **It needs room for the whole volume** at the new protection: the old
  copies are kept for at least an hour after each block moves, in case the
  pool has to go back to an older copy of its records. The dialog shows the
  room needed and the room the pool has, and refuses if there isn't enough.
- **Less protection warns you**: if an account is lost, files in the volume
  can be lost.
- **It keeps within the accounts' daily limits** (see [Rebalancing and daily
  limits](#rebalancing-and-daily-limits)). When the share for upkeep is used
  up, the move waits for the next UTC day, and the card says so. Raising a
  limit lets it go on at once. A large volume on Google Drive can take
  days.
- **It goes on after a restart**, from where it was. A locked private volume
  moves too.
- **When it can't go on** -- an account not answering, no room -- the card
  says why and it tries again every ten minutes. If that lasts half an hour,
  you get an alert.
- **To stop it**, choose the old protection again. What has moved moves
  back.

The API is `PATCH /api/volumes/{name}` with `profile`. `GET /api/volumes`
shows a volume moving with `moving`: `from`, `to`, `done` and `total` (bytes),
and while it waits `paused` (`limits`, `unreachable`, `space` or `error`)
and `paused_until`.

### Rename

*Rename* gives the volume a new name, with the same rules as a new one.
Shares keep their own names, so computers using them go on as before, over
every protocol, and Kubernetes volumes too. Locks held over WebDAV and NFS
stay held.

A private volume must be open to be renamed: its key is sealed to its name.
If TritonDrive stops in the middle of a rename, it finishes it when it
starts.

The API is `PATCH /api/volumes/{name}` with `name`.

### Description

*Add description* (or *Edit description*) gives the volume a note of up to
500 characters about what it holds and where it comes from. *Create volume*
takes one too. The card shows it under the name, cut off after three lines;
hover over it to read the rest. Leave it empty to remove it.

- **Only administrators see and change it.** People with shares never see
  the volume behind them, or its description.
- **It goes with the volume**: through a rename, and to a new machine that
  imports the pool, because it is kept in the pool's own records.
- **A locked private volume takes one too**: it isn't part of the files.
- Each change is in the activity log, with the old and new text.

The API is `PATCH /api/volumes/{name}` with `description` (`""` removes
it), or `description` in `POST /api/volumes`. Too long is 400 `invalid`.

### How it saves

A save -- a program's sync, a closed file, a finished upload -- returns
once it is in your accounts ([When a save is done](#when-a-save-is-done)).
*How it saves* on the card's menu changes that for one volume:

- **Wait for your accounts** (the default): nothing a save has finished
  is lost with this machine.
- **Faster saves**: a save returns once it is on this machine's disk, and
  reaches the accounts a few seconds later. If this machine or its disk
  is lost, those last few seconds of saves are lost with it.

Faster saves are for databases, virtual machine disks and Kubernetes
volumes: programs that sync after every write, which waiting for the
accounts would slow to a few writes a second.

- The card shows *Faster saves*, and *Storage pool* names every volume
  with them.
- The card says how long saves waited for the accounts, on average over
  the last 100, and how many took too long and failed.
- Each change is in the activity log.
- It goes with the volume to a new machine that imports the pool.

The API is `PATCH /api/volumes/{name}` with `fast_saves`. `GET
/api/volumes` gives `fast_saves`, and `saves` with `count`, `failed`,
`average_seconds` and `longest_seconds`.

### Make private

*Make private* gives a normal volume a key of its own, as if it had been
made with *Private* ticked: after a restart it is locked until a member or
an administrator opens it (see [Private volumes](#private-volumes)). It asks
first. Nothing is uploaded again: TritonDrive wraps each file's key with the
volume's key, in the background, and saves fresh copies of its records.

What it can't do: someone with this machine's recovery key and an old copy
of its records can still read the files in the volume now, until those files
change. If that matters, make a new private volume and copy the files into
it instead.

A private volume can't be made normal again. The API is `POST
/api/volumes/{name}/private`.

## The file browser

Administrators browse a volume with *Browse* on *Volumes*; everyone else
browses their shares from *My shares* (ADR-0051). Besides listing,
uploading and downloading, it does this (ADR-0060):

- **Trash.** What you delete in the web app goes to the trash. *Trash*,
  above the file list, shows what was deleted, where from, by whom and
  when.
  - *Restore* puts an item back where it was, making folders that are
    gone. If something has its name now, it comes back beside it, as
    "report (2).pdf".
  - *Delete forever* removes one item. *Empty trash* removes them all.
  - Items are removed 30 days after they were deleted. Until then they
    count towards the volume's size limit.
  - Administrators see a volume's whole trash. Everyone else sees, in
    each share, what was deleted from its folder, by anyone. They
    restore and remove only where the share lets them write.
  - Only the web app's deletes go there. Files deleted over WebDAV, SFTP,
    SMB, NFS or S3 are gone at once, as before: snapshots keep them.
- **Uploads ask first.** If a file of that name is there, you choose
  *Replace*, *Keep both* or *Skip*, for that file or for all. A replaced
  file goes to the trash. A file is put in place only when all of it has
  come, so a broken upload leaves the old file as it was.
- **Big files** (over 32 MiB) go up in pieces. If the connection drops,
  the upload goes on from where it stopped. One left unfinished for a
  day is removed, and holds its space until then.
- **Folders.** Drag a folder in, or use *Upload folder*. A dragged folder
  keeps its empty folders. One picked with *Upload folder* doesn't:
  browsers leave them out.
- **Several at once.** Tick files and folders to delete them, move them
  to another folder, or download them as one zip.
- **Zip downloads.** *Download as zip* on a folder's menu, or *Download*
  with entries ticked. The zip is made as it downloads, not compressed.
  Links aren't in it. Files you may not read are left out and listed in
  `NOT INCLUDED.txt`. It works when looking at a snapshot too.
- **Search** finds files and folders by name, in the folder you are in
  and below it: every word you type, in any case, at most 500 results.
  It doesn't look inside files.
- **Previews.** Click a file to look at it: pictures, PDFs, sound,
  video, and text up to 1 MiB. *Previous* and *Next*, or the arrow
  keys, go through the folder. Web pages and SVG files show as text, so
  nothing in a file runs in the web app.
- **The activity log** doesn't record any of this, like other changes to
  files.
- **For scripts.** Under `/api/files/{volume}`, or `/api/me/files/{share}`
  for a share's user: `trash`, `uploads`, `search` and `zip`.
  `PUT …/content` still replaces a file that is there, as before, unless
  you add `exists=fail` or `exists=keep`.

It also copies, shows thumbnails, and shares by link (ADR-0061,
ADR-0062):

- **Copy to…** on an entry's menu, or with entries ticked, copies them
  into a folder you pick.
  - In the same volume or share, a copy takes no time and no space,
    whatever its size: it uses the blocks already stored, and nothing is
    sent to the clouds. It takes space only as it is changed.
  - A name already there gets a number: "report (2).pdf". A copy never
    replaces anything.
  - WebDAV `COPY` and S3 `CopyObject` copy the same way.
  - Administrators can copy into another volume too. That copy reads and
    writes every byte, so it runs in the background: the file browser
    shows how far it got, with *Cancel*. What was copied before *Cancel*
    stays. A copy running when the node stops is stopped, not resumed.
  - Looking at a snapshot, administrators can copy entries out of it
    into the live volume.
- **Thumbnails.** Pictures (JPEG, PNG, GIF, WebP, BMP) show a small
  version in the list. *Grid* above the list shows large ones; the
  browser remembers the choice.
  - They are made when first shown, two at a time, at most 256 pixels a
    side, and kept in the volume. They take a little of its space. Within
    an hour of a picture changing or going, its old thumbnail is removed.
  - Files over 50 MiB, and pictures over 100 megapixels, get none.

### Public links

A public link lets anyone with its address see and download a file or a
folder, with no account. Nothing can be changed through a link.

- **Off until you turn them on**, in *Settings → Public links*. Then:
  - administrators can make links to anything in any volume;
  - users can make links only in shares that allow it: tick *Let users
    make public links* on the share.
  Turning links off, for the node or for a share, stops every link at
  once. They are kept, and work again when turned back on.
- **Making one.** *Share link…* on a file's or folder's menu. Choose how
  long it works (30 days unless you choose, or never) and, if you like,
  a password. Send the password some other way than the link.
- **What it shows.** A file's link shows the file, with a preview and
  *Download*. A folder's link shows the folder and what is in it, with
  thumbnails, previews, downloads, and *Download all* as one zip.
- **It reads as you.** A link shows what its maker may read now. If they
  lose access, or the file is deleted, moved out of the share, or in the
  trash, the link stops working. Renamed or moved inside the share, it
  keeps working.
- **Passwords.** Wrong passwords count in sign-in protection, by
  address. The right one lets that browser in for 12 hours.
- **Managing them.** Each person sees their own links with *Share link…*
  and, for users, on *My shares*: the address, how many downloads, when
  it was last used. Administrators see every link on *Sharing → Public
  links* and can remove any. The address is shown only to whoever made
  the link.
- **The activity log** records links made, changed and removed, and
  turning links on or off. Opening a link isn't recorded; downloads are
  counted.
- **The address** is your `TD_PUBLIC_URL` followed by `/l/` and a code.
  Without `TD_PUBLIC_URL` the web app uses the address you opened it at.
  The node must be reachable from where people open the link: put it
  behind a reverse proxy with HTTPS for links outside your network.
  Search engines are told not to index link pages.
- **Private volumes.** A link into a locked private volume says it isn't
  available now, until the volume is opened.
- **Moving the pool to a new node** (an import) leaves links behind.
- **For scripts.** `GET/POST /api/me/links`, `PATCH/DELETE
  /api/me/links/{id}`; for administrators `GET /api/links`, `DELETE
  /api/links/{id}`, `GET/PUT /api/settings/links`. Copies:
  `POST …/copy` (`from`, `into`) under the file API; to another volume,
  `sources`, `volume` and `into`, then `GET /api/copies` and
  `POST /api/copies/{id}/cancel`. Thumbnails: `GET …/thumbnail?path=`.

## Volume snapshots

A snapshot is a read-only copy of a whole volume as it was at one moment
(ADR-0021). Taking one is instant whatever the volume's size; it takes
space only as files it saw change or are deleted. They protect against
deleted and overwritten files and ransomware reaching a share; they are
not a backup, since they live in the same pool under the same key.

- **Schedule.** Every volume starts with one: keep 24 hourly, 14 daily and
  8 weekly snapshots, about two months. *Volumes → Snapshots* changes how
  many of each are kept; one is taken in each hour, day, week or month,
  whichever is the shortest you keep, and older ones beyond the counts are
  deleted. Setting them all to 0 stops new ones and keeps those already
  taken. Days start at midnight in the server's time zone (`TZ`).
- **By hand.** *Take snapshot now*, with an optional label; these are kept
  until you delete them.
- **Space.** A volume's size limit counts its current files only; the
  snapshots dialog shows how much only snapshots hold. When the pool is
  full, writes fail until you delete snapshots or add space: snapshots are
  never deleted to make room, so filling the disk cannot flush them out.
- **Lock.** *Lock each snapshot for N days*: until a snapshot is that old,
  nobody can delete it -- administrators included -- and its volume cannot
  be deleted. This protects your files if an administrator's sign-in is
  stolen. Lowering the setting doesn't unlock snapshots already taken, and
  locked snapshots can't be deleted to free space. Off by default.
- **Restore** from the file browser: pick a snapshot in the *Version* list,
  then *Restore* a file or folder, or *Restore volume* at the top. Either as
  a copy beside it (named like `report (restored 2026-11-27 10.00).docx`),
  or in place; in place first takes a "Before restore" snapshot, so you can
  undo it. Restores are instant: nothing is copied or uploaded.
- **Previous Versions on Windows** (SMB image): right-click a file or folder
  on a mapped share, *Properties → Previous Versions*, to open, copy or
  restore an earlier version. People see the snapshots of the shares they
  may read, read-only. On Linux, `mount -t cifs ... -o snapshot=<time>`
  mounts one; `smbclient`'s `allinfo` lists them.
- **Earlier versions over any protocol** (ADR-0029). Every share has a
  hidden folder at its top, `.tritondrive-snapshots`, with one read-only
  folder per snapshot, named after its time in UTC
  (`@GMT-2026.11.28-10.00.00`), holding the share as it was then. It
  isn't listed, so backup and sync tools don't copy every snapshot: type
  its name after the share's address -- Explorer's address bar, Finder's
  *Go to Folder* (⇧⌘G), `cd` over NFS or SFTP. The share's *How to
  connect* dialog shows the address. Copy a file out to get it back;
  over WebDAV, Explorer and Finder copy it on the server. People see the
  snapshots of the shares they may read, with the permissions the files
  had then.
- **Purging something everywhere.** A file deleted today stays in the
  snapshots that saw it until they are deleted. To remove it for good,
  delete those snapshots.
- **Deletions, restores and schedule changes** are logged at the info level.

## Small files

Every block normally becomes two or three objects at the providers, and its
upload finishes before the write does. A folder of thousands of small files
copied one at a time would mean thousands of slow uploads. With `TD_PACK=on`
(the default, with the cache on) files under 1 MiB -- and the last, partial
block of bigger ones -- are instead:

1. **saved on this node's disk** (flushed to disk and recorded) first;
2. **uploaded together** in packs of about 4 MiB, as soon as 4 MiB have
   gathered, after 5 seconds, or at once when a save needs them, so
   providers get one object for many files and see neither how many small
   files there are nor their sizes.

A file's close waits for its pack to go up ([When a save is
done](#when-a-save-is-done)), but files copied together share packs.

**What it costs, with faster saves.** On a volume with *Faster saves*, a
close returns once the file is on this node's disk. Until its pack is up
-- seconds, or longer while the providers are unreachable (the files wait
and keep retrying) -- a small file exists only on this node's disk. If that disk fails in the meantime, those
files are lost. The *Storage pool* page says how many are waiting
(`tritondrive_cache_bytes{state="waiting_for_pack"}` in Prometheus). Metadata
snapshots, and the changes that go up every 5 seconds, wait for waiting
files to go up first, so moving the pool to new hardware never finds a
file that never reached the cloud. Set `TD_PACK=off`
to upload every block before the write returns, at the old speed.

**A pack beyond repair.** If accounts lose more of a pack than its
protection covers, some of its small files may still read: those whose
data was all on what is left. The next check moves them into a new pack,
fully protected again, and the *Storage pool* page lists only the files
that really can't be read (ADR-0063).

**Syncs, with faster saves.** On a volume with *Faster saves*, a program
that syncs a file it is still writing -- an NFS client's COMMIT, an
fsync, an S3 multipart part -- gets the same promise for the blocks it may
change again: the block still being filled, and one a random write
changed. They are saved on this node's disk when the sync returns and go
up 10 seconds later, unless a later sync replaced them first; those never
go up (ADR-0035). Closing the file uploads what is left before the close
returns, as before. Until then, those seconds of synced writes exist only
on this node's disk (`tritondrive_cache_bytes{state="dirty"}`). On other
volumes, every sync uploads its blocks before it returns.

**Small synced writes, with faster saves.** Databases, virtual machine
disks and mail stores write a few KiB at a time, all over a file, and sync
after each write. Each of those syncs used to re-encrypt a whole 4 MiB
block: about 30 a second for one file. On a volume with *Faster saves* and
`TD_WRITE_LOG=on` (the default, with the cache on), a sync of such writes
adds them, encrypted with the file's own key,
to a log in the `writelog` folder of the data directory, and returns once
the log is on disk. Syncs that arrive together share one flush to disk.
Every client reads the writes at once, whatever the protocol. They are put
into the file's blocks (*merged*) once the file has been quiet for a
second, at the latest after 10 seconds, and before a snapshot, a closed
file or a change of its time. Then they go up as other synced blocks do.

- **What it costs.** As with other synced writes, until they are merged
  and uploaded -- seconds -- they exist only on this node's disk. Up to
  256 MiB of them are kept in memory; past that, syncs re-encrypt blocks
  as before.
- **After a crash or a kill,** TritonDrive reads back what the log holds
  when it starts and merges it within a second. It logs how many bytes it
  took back (`took back synced writes not merged before the node
  stopped`).
- **Private volumes** don't use the log: their keys may be locked at the
  next start.
- **If the log's disk fails,** the log stops taking writes and syncs
  re-encrypt blocks as before (`tritondrive_write_log_broken`).

Set `TD_WRITE_LOG=off` to turn it off.

**Reading them back.** When two small files from one pack are read within
30 seconds of each other, the whole pack is downloaded at once and kept in
the cache, so the rest of a folder being copied out comes from this node's
disk instead of one request per file.

Deleting files leaves gaps in packs; hourly, packs less than half full are
rewritten and the old ones deleted after the usual grace period. Files
written while packing was off (`TD_PACK=off`) stay one object each when it
is turned on: they are not repacked.

## Recovery keys, passphrases and the master key

Everything — file contents, file names in snapshots, provider credentials —
is encrypted under a master key. TritonDrive keeps it only sealed, in *key
slots* (ADR-0044): in `keyslots.json` in the data directory and, without
this machine's own, with the pool in the clouds. *Settings → Encryption
keys* lists them:

- **This machine**: the key file `kek.key` in the data directory, or the key
  `TD_KEK` names, opens it when TritonDrive starts. Back up the data
  directory as a whole: the key file opens nothing without `keyslots.json`.
- **Recovery keys**: *Add recovery key* shows one once, `TDRK1-…`. Copy or
  download it, and keep it away from the machine: on paper, in a password
  manager, with someone you trust.
- **Passphrases**: *Add passphrase*, 12 characters or more; four or five
  unrelated words work well.

Either opens the pool on a new machine. Without one, a pool cannot be
imported anywhere, by anyone: Settings warns until there is one, and the
last one cannot be removed. Each change asks for your password again (or,
with an identity provider, a sign-in there).

**One that got out**: remove its slot, then *Rotate master key*. Removing
it is not enough on its own: the pool's copy of the slots from before
still opens with it.

**Rotate master key** makes a new master key, wraps every file's key and
every stored secret again under it, takes fresh metadata snapshots, and
removes the old one from every slot, here and in the clouds. It runs in the
background -- on the bench, a second or so for 300 files -- while files
stay readable and writable, and if TritonDrive stops, it goes on at the
next start. Recovery keys and passphrases keep working. It does not encrypt
the files again: someone who already has the old master key and an old
copy of the pool's metadata can still read the files that have not changed
since, and a provider that keeps deleted objects (a versioned bucket, a
trash) keeps old snapshots.

**From before key slots**: the first start makes the old key file the
master key, so everything opens as before, and gives the node a new key
file. A recovery key downloaded before still opens the pool until you
rotate; Settings says so.

**With `TD_KEK`**, the key it names opens this machine's slot, and still
does after a rotation: always start with the same one. To replace it, start
a node with a new `TD_KEK` and an empty data directory, and import the pool
with a recovery key.

## Security level: unlocking after a restart

Everything TritonDrive stores is encrypted. The security level (ADR-0049)
says what unlocks it after a restart.

| Level | After a restart | If someone takes the machine or its disk |
| --- | --- | --- |
| 1. **Automatic** | Unlocks by itself, with the key file in the data directory. | They can read everything. |
| 2. **Your network** | Unlocks by itself while it can reach your Tang server. If it can't, it waits for an administrator. | It stays locked once it's away from your network. |
| 3. **Administrator** (recommended) | Waits for an administrator to sign in. | It stays locked. They would have to guess an administrator's password. |
| 4. **Recovery key only** | Waits for a recovery key or passphrase. | It stays locked, even if they know a password. |

- A recovery key or passphrase unlocks it at every level.
- No level turns encryption off. The level only decides how well this
  machine's own disk is protected.
- Pick *Automatic* if the machine is in a locked room, or its disks are
  already encrypted. Pick a higher level if the machine is shared or easy
  to take.
- At levels 2, 3 and 4, losing every way in means losing your files. So
  those levels need a recovery key or passphrase first: two at level 4.
  Keep them away from the machine.

Two options, at levels 2 and 3. Both are off unless you turn them on:

- **Service accounts can unlock it.** A service account's client, such as
  the CSI driver, unlocks it when it connects. Useful when nobody is around
  after a restart.
- **Any user can unlock it**, not only administrators.

Each option adds people who could read everything from a copy of the disk,
with their own password or token. Once unlocked, each person still sees
only their own shares.

Sign-ins through the web app, WebDAV and SFTP can unlock it, and a service
account's token can. SMB, NFS and S3 can't: they never send the password
itself. With an identity provider, an administrator unlocks it with their
share password: make one in *Settings* before choosing level 2 or 3.

### Choosing it

**In the web app.** First-run setup asks, with *Administrator* picked. It
makes your recovery key before it sets the level. *Settings → Security
level → Change* changes it later, with your password. With an identity
provider there is no setup page: choose it in Settings.

**In the Docker settings.** Set `TD_SECURITY_LEVEL`, and the web app shows
the level but can't change it. Someone who gets into an administrator's
account can't lower it.

```yaml
services:
  tritondrive:
    environment:
      TD_SECURITY_LEVEL: network
      TD_TANG: http://tang.lan#<thumbprint>
      TD_UNLOCK_ALSO: services
```

- `TD_TANG` lists the Tang servers for level `network`. The thumbprint is
  what `tang-show-keys` prints on the server. At start, TritonDrive adds
  each one it doesn't have yet, once its key matches the thumbprint. You
  can also add them in *Settings → Tang servers*.
- `TD_UNLOCK_ALSO` turns the options on: `services`, `users`, or
  `services,users`.
- `TD_KEK` names a key that unlocks TritonDrive by itself. So it only goes
  with level `automatic`; with any other level, TritonDrive won't start.
- A data directory with no level, from before levels or set up without the
  web app, stays at *Automatic* until you choose one.

A new value applies at the next start, once TritonDrive is unlocked the old
way. If it can't apply yet -- level `network` with no Tang server, say --
TritonDrive keeps the old level, and Settings says *Waiting to switch to …*
and why.

### When it is locked

After a restart at levels 2 to 4, the web app shows *TritonDrive is
locked*, and the log says what unlocks it.

- Sign in with an account the level allows, or choose *Use a recovery key
  instead*.
- Until it unlocks, nothing is served. NFS clients wait and carry on
  afterwards. A new NFSv3 mount fails until then. SMB and S3 refuse.
- Once unlocked, everything starts as usual. Private volumes still wait for
  their own holders.
- The container stays healthy while locked, so Docker doesn't restart it.
- To hear about it when it happens, add an alert destination
  ([Alerts](#alerts)).

### Changing it

- **Lowering the level, or turning an option on,** only adds ways in.
  Lowering to *Automatic* also drops the others: the key file unlocks it
  by itself.
- **Raising the level, or turning an option off,** removes ways in. Then
  TritonDrive replaces its master key, as *Rotate master key* does, so an
  old backup of the data directory can't unlock the new one. Files aren't
  encrypted again: a backup taken before is only as safe as the old level.
- **People** work the same way. A new administrator gets a way in, and a
  removed one causes a new master key. The last administrator who can
  unlock it can't be removed, and the only Tang server can't be removed at
  `network`.
- **A change that leaves too few ways in is refused,** and says why.
- **On a new machine,** the old machine's level isn't used: the new one
  keeps its own. If the old machine used another level, not *Automatic*,
  administrators see it at the top of every page and choose: *Switch to …*
  or *Keep …*. Not when `TD_SECURITY_LEVEL` sets the new machine's level.

**A lost key file at Automatic.** TritonDrive starts locked. Unlock it with
a recovery key or passphrase. It makes a new key file and replaces the
master key.

## Private volumes

A volume made with *Private* ticked (ADR-0045), or made private later
([Make private](#make-private)), has a key of its own, which
this machine does not keep. After TritonDrive starts, it is **locked**: its
files are refused over every protocol, and its card says *Locked*. It opens,
for everyone and every protocol, when someone who holds its key signs in
with a password, or opens it from its card:

- **Who holds it**: its members -- the users its shares give access to, and
  those its shares' NFS clients act as -- every administrator, this
  machine's recovery keys and passphrases, and the Tang servers you chose
  for it (below).
- **What opens it**: a member's or an administrator's sign-in with their
  password, to the web app or to a share over WebDAV or SFTP; *Open* on its
  card, or on the share's page in *My shares*, with your password or, as an
  administrator, a recovery key or passphrase. With an identity provider, use your share password. SMB, NFS
  and S3 never open it -- they do not see a password -- but use it once it
  is open.
- **Lock** on its card locks it again; so does a restart. Programs with its
  files open get errors.

While locked, NFS clients are refused the mount, and SMB clients are told
the share does not exist (`mount error(2)` on Linux, "the network name
cannot be found" on Windows): Samba cannot enter its folder.

Someone who stops being a member, or a recovery key or passphrase that is
removed, loses their copy of the key, and the volume gets a new key the next
time it is open. A password changed under *Settings → Password* keeps its
copies, sealed again for the new password, so locked volumes still open
with it. A password an administrator sets gets new copies of the open
volumes only.

What it keeps safe is the files' contents, from someone who has this
machine, its key file or its disk, and the clouds, but none of the holders'
secrets. File names, sizes and folders are not: they are in the metadata,
under the master key. Administrators can always open every private volume.

### Unattended clients: service accounts

A Kubernetes cluster or a backup job has nobody to type a password. Give it
a **service account** (ADR-0046): a user with no password, whose token opens
the private volumes of its shares.

1. *Shares → Users → Add service account*. Copy its token (`TDSA1-...`):
   it is shown once. Keep it as a secret -- a Kubernetes Secret.
2. In the share, have the cluster's NFS client network act as the service
   account, and tick *Clients wait while the volume is locked*.
3. Open the volume once (its card's *Open*): the service account gets its
   copy of the key then.

After a restart, NFS clients of that share wait -- reads and writes stall,
and an NFS 4.2 mount waits -- instead of failing, and go on within 15
seconds of the volume opening. Mount over NFS 4.2: an
NFS 3 mount made while the volume is locked fails, though one made earlier
waits. The client opens the volume with its
token, and they go on:

```sh
curl -X POST -H "Authorization: Bearer $TOKEN" https://nas.example.com/api/service/open
```

It answers the account's shares and whether their volumes are still locked
(`403 volume_locked` if the account holds no key to one yet).
`GET /api/service/shares` lists them without opening anything.

*Make a new token* in the account's menu replaces the token: the old one
stops at once, and each private volume it held gets a new key the next time
it is open. The node never keeps the token, so a restart still locks the
volume until the client sends it again.

### Kubernetes: the CSI driver

TritonDrive's CSI driver (ADR-0047) mounts a share as a Kubernetes volume
and sends the service account's token for you: when a pod using it starts,
and again every minute or so while it runs. After a restart of TritonDrive
the volume opens again within about a minute and a half, with nobody
signing in, and pods carry on: their reads and writes wait meanwhile.

1. Set up the service account and the share as above: the share's NFS
   clients are the cluster nodes' network, acting as the service account,
   with *Clients wait while the volume is locked*. Open the volume once.
2. Build the driver's image and push it where the nodes pull from:

   ```sh
   docker build -f build/docker/Dockerfile --target csi -t registry.example.com/tritondrive-csi .
   ```

   Put that image in `deployments/kubernetes/tritondrive-csi.yaml` and
   apply it: the `csi.tritondrive` driver, and a DaemonSet running it on
   every node.
3. For each share, a Secret holding the token, a PersistentVolume and a
   claim: `deployments/kubernetes/example.yaml`, with TritonDrive's address
   (`url`, its public URL) and the share's name. Pods on any nodes may use
   the claim at once (`ReadWriteMany`).

Every NFS commit waits for the accounts ([When a save is
done](#when-a-save-is-done)). For a volume that holds databases or other
pods that sync after each write, turn on *Faster saves* ([How it
saves](#how-it-saves)).

Use `https` for `url`: the token is sent at every call. If TritonDrive's
certificate is from your own authority, put the authority's certificate in
the Secret as `ca.crt`. The nodes need the kernel's NFS client; the image
brings `mount.nfs`. The manifest expects kubelet's files under
`/var/lib/kubelet`.

A pod whose volume is refused stays *ContainerCreating*, and `kubectl
describe pod` says why: a wrong or replaced token (`TritonDrive refused the
token in the volume's Secret`), a volume the service account holds no key
to yet (open it once), a share it is not a member of. Put the right token
in the Secret: kubelet's next try reads it. After *Make a new token*,
running pods keep their mounts until TritonDrive next restarts; update the
Secret before then.

### Opening with no one there: Tang servers

A **Tang server** on your network (ADR-0048) can open the private volumes
you choose whenever TritonDrive starts, with nobody signing in and no token
sent: the way clevis opens an encrypted disk at boot. The volume stays
locked where the server can't be reached -- a stolen machine, or the
clouds and a copy of the data elsewhere.

That is weaker than a password: anyone who starts TritonDrive's data where
the server answers opens the volume. Choose it for volumes whose threat is
the machine or its disks taken away, not someone on your network.

1. Run Tang on another machine: `apt install tang` (Debian, Ubuntu) or
   `dnf install tang` (Fedora, RHEL), then `systemctl enable --now
   tangd.socket`. It listens on port 80.
2. *Settings → Tang servers → Add Tang server*: its address
   (`http://tang.example.lan`), then *Check*. On the Tang server, run
   `tang-show-keys` (with its port, if not 80): add it only if it prints
   the thumbprint shown. Your password confirms it.
3. In a private volume's menu, *Tang servers*: tick the server. The volume
   must be open for the server to get its copy of the key: its card says
   *Opens through Tang* once it has.

TritonDrive asks each server at start and every minute. Settings shows
whether it answers. While it doesn't, the volume stays locked, and opens a
minute or so after the server is back.

Rotate Tang's keys with `tangd-rotate-keys`, and wait a few minutes before
deleting the old (hidden) keys: TritonDrive moves to the new ones at its
next asking, trusting them because the old keys signed them. If the old
keys go first, each volume needs opening once more. If the server's keys
are replaced outright, Settings says its keys changed: *Check its keys*
compares the new thumbprint as when adding it.

Unticking a server takes its copy of the key away, and the volume gets a
new key the next time it is open. A server that opens a volume can't be
removed until no volume uses it.

## Move to a new machine, or recover from a lost one

1. Start a fresh node. For a pool from before key slots, start it with the
   old key file: `TD_KEK=local:///path/to/recovery.key`.
2. Create an administrator (or sign in through the identity provider), and
   register the pool's accounts under **the same account names** as before.
3. *Storage pool → Look for pools*, enter a recovery key or passphrase,
   then *Import*. The node restores the
   newest metadata snapshot (taken every 15 minutes and at shutdown):
   volumes and their snapshots, files, shares and share users. Then it
   applies the changes made after that snapshot, which reached the
   accounts within seconds of being made ([Changes as they're
   made](#changes-as-theyre-made)). The result says how far it got: at
   most the last few seconds before the old machine was lost are missing.
   Blocks nothing names any more are cleaned up.
4. The new machine keeps its own [security
   level](#security-level-unlocking-after-a-restart). If the old machine
   used another one, a warning at the top of every page says which.
   *Switch to …* uses it, with your password. *Keep …* keeps the new
   machine's. Until you choose, the new machine stays at its own level: at
   *Automatic*, it unlocks by itself.
5. People's SMB passwords, S3 keys, second sign-in steps and app
   passwords stay behind. They make new ones, and add their app again.

## Day to day

- **Health** is on *Storage pool*: *Healthy*, *Repairing* (some blocks lack
  a copy; the repair worker is restoring them) or *Needs attention* (an
  account is unreachable, full or refuses its credentials, and its card
  says which; or too few accounts take uploads for a volume's protection).
- **An account refuses its credentials** -- *Sign-in refused*, *Key
  refused* or *App secret refused* on its card. TritonDrive goes on without
  it: new data goes to the other accounts, if there are enough of them, and
  what it holds is read from them. Google ends a sign-in when its user
  removes the app's access, and, while the OAuth client's consent screen
  is in *Testing*, after 7 days
  (publish it: see *Setting up the NAS*); Microsoft when its user removes
  the app's access; S3 refuses a key that was deactivated or replaced. Give
  the account new credentials from its card or its menu (ADR-0042):
  - **Google Drive**: *Sign in again*, as the same Google account --
    TritonDrive suggests it. Another Google account is refused: it is other
    storage, to add as an account of its own.
  - **OneDrive**: *Sign in again*, as the same Microsoft account, in the
    same way. *App secret refused* needs no new sign-in: the Microsoft
    app's secret expired or was replaced. Enter a new one in Settings,
    under *OneDrive sign-in*; *Open Settings* on the card goes there
    (ADR-0053).
  - **S3**: *Change key*: the new access key and secret, for the same
    bucket. TritonDrive checks the key reaches the bucket and sees the
    pool's data there before it keeps it.
  The account is healthy again at once, with its data where it was. If the
  key was only deactivated, activate it again and *Refresh* the account.
- **Checks**: a light check (every shard exists) runs daily and a deep check
  (read and verify everything) monthly; both can be started by hand.
  Problems found are repaired.
- **Grow**: add an account to the pool at any time. More accounts make more
  redundancy profiles available.
- **Retire an account**: *Drain* moves its data to the others (redundancy
  never drops meanwhile); when it shows *Drained*, *Remove* it. The pool
  refuses to drain below what the volumes' profiles need.
- **Space**: deleted files' blocks are kept for at least three snapshot
  intervals (ADR-0013), then deleted -- or, if a volume snapshot saw them,
  until the last such snapshot is deleted. On OneDrive TritonDrive deletes
  for good, so nothing it deletes fills the recycle bin. Where OneDrive
  refuses that, what it deletes goes to the bin, which counts as used
  space until Microsoft empties it, 30 days on. The account's card says
  how much the bin holds.
- **The trash**: what is deleted in the web app is kept for 30 days and
  counts towards the volume's size until then. *Empty trash* frees it
  at once ([the file browser](#the-file-browser)).

### Changes as they're made

The pool's records -- volumes, folders and files, users, groups and
shares, and where each block's pieces are -- live on this machine. If the
machine is lost, a new one brings them back from the accounts. So every
change goes to the accounts within seconds of being made (ADR-0066):

- Every 5 seconds, what changed goes up as a small, sealed batch. The
  files' data goes first: a batch never names data the accounts don't
  have yet.
- Each batch goes to as many accounts as your strongest protection can
  lose, plus one: two for Mirror and Parity, three for Mirror ×3 and
  Parity ×2, one if every volume uses Single.
- Every 15 minutes, and at shutdown, a full copy of the records goes up
  too, as before. The batches older than it are deleted.
- After a restart, the batches start again once the first full copy is
  in, which TritonDrive takes at once.

*Storage pool* says how it stands, under the figures: *Recent changes:
each goes to 2 accounts within seconds*. If changes can't get to the
accounts, it says since when they are only on this machine, and after 10
minutes an urgent alert says so too. If an account said TritonDrive was
sending too fast, it says how often changes go for now, and that saves
wait longer.

So that changes can always follow the files, a volume can only save new
files while as many accounts take uploads as a batch goes to. With Parity
on one volume, a Single volume also needs two (see below).

### When a save is done

A save returns once what it saved is in your accounts, with its volume's
protection, together with every change made before it (ADR-0067). A
save is:

- a program's sync (fsync), and closing a file it wrote, over SMB, SFTP,
  WebDAV, NFS and the mount;
- an NFS commit, and an NFS write that asks to be safe at once;
- an S3 upload, and each part of a multipart one;
- an upload in the web app (its file is in place, under its name, in your
  accounts);
- a flush, or a write that asks to go straight to disk, on an NVMe/TCP
  disk.

Renames, deletes and new folders alone don't wait: they go with the next
batch, within 5 seconds. A save made after them carries them too.

- **How long it takes.** A save sends its data at once, then waits for a
  batch of changes cut after it. A batch goes as soon as the one before it
  is up, and saves made meanwhile share it. So a save takes about two
  trips to your accounts: around a fifth of a second to a cloud 50 ms
  away. A program that copies files one at a time waits that long for
  each; copying several at once is faster.
- **If an account says TritonDrive is sending too fast,** batches go less
  often for a while: a second apart, up to five, until the accounts have
  taken everything for ten seconds. Saves wait that much longer. The
  *Pool* page says so. Under constant saving, batches go up to ten a
  second: on Amazon S3, which charges per request, that can cost about $4
  a day per copy. Give a volume that saves all day *Faster saves*.
- **If the accounts don't answer,** a save waits up to 30 seconds, then
  fails with an I/O error, so the program knows it isn't safe yet (the
  web app and the API say *503 not_saved*). What it saved is on this
  machine and keeps going up.
- **After a restart,** saves wait for the first full copy of the records,
  which TritonDrive takes at once.
- **With the system records in a database server** (`TD_DATABASE` other
  than SQLite), a save waits for its data only: the records are as safe as
  that database.

A volume can have *Faster saves* instead ([How it
saves](#how-it-saves)).

**Upgrading from a version before this.** Every volume now waits for the
accounts, existing ones included. Before upgrading, decide which volumes
hold databases, virtual machine disks or Kubernetes volumes, and turn on
*Faster saves* for them straight after.

### When too few accounts take uploads

Every block is saved with all the pieces its protection asks for, or not
at all (ADR-0065). Parity saves three pieces, on three accounts, so any one
account can be lost. TritonDrive never saves fewer to keep a copy going.

So when an account stops taking uploads -- it reached its daily limit,
refuses its sign-in, doesn't answer or is full -- new data goes to the
other accounts. If there aren't enough of them, saving new files to the
volumes with that protection fails:

- The copy fails with an error. What was already saved is safe, and reads
  go on as usual.
- *Storage pool* shows *New files can't be saved to volume …*, with how
  many accounts the protection needs and how many take uploads now.
- After 10 minutes, a warning alert says so, and "Fixed: …" when it ends.
- Work TritonDrive does on its own -- packing small files, changing a
  volume's protection -- waits and tries again later.

The changes to the pool's records need accounts too: as many as your
strongest protection can lose, plus one ([Changes as they're
made](#changes-as-theyre-made)). A volume whose own protection needs
fewer still needs that many to save new files.

An account that only refuses for a moment, because it is sending too fast,
doesn't do this: TritonDrive waits up to 45 seconds for it.

To avoid it, keep one account more than your protection needs: four for
Parity, three for Mirror. Then one account can rest for the day, or be
signed in again, while files go on being saved with full protection.

## Activity log

TritonDrive keeps a record of who changed what, and when (ADR-0059).
Administrators see it on *Activity log*, under *System*.

- **What's in it.**
  - Every change an administrator makes: users, groups, service
    accounts, shares, volumes (with snapshots, restores and file
    permissions), disks, cloud accounts, the pool, encryption keys, Tang
    servers, the security level, alerts and sign-in settings.
  - People's changes to their own account: password, second step,
    recovery codes, app passwords, SMB password, S3 keys, share password,
    and signing out other browsers.
  - Signing in to the web app and signing out, unlocking after a restart,
    sign-in links made on the node, and addresses blocked after wrong
    passwords.
  - Long jobs, such as a check or a rebalance: who started one, and when
    it finished. TritonDrive's own entries say *TritonDrive* as who, and
    sign-in links made on the node *Someone on the node*.
- **What isn't.** Changes to files themselves (uploads, deletes, renames),
  each WebDAV, SFTP or SMB connection, changes that were refused, and
  things people only looked at.
- **Each entry** says when, who, from which address, how (web app or
  command line), and what happened, in a sentence. Below it, what changed:
  the old and new values. Passwords, keys and other secrets are never in
  it: it only says they changed.
- **Finding things.** Filter by person, area or dates, or search for
  words. *Show older* goes further back.
- **Download CSV** downloads every entry the filters pick, for a
  spreadsheet. Times in it are in UTC.
- **How long.** A year. Older entries are removed once a day.
- **Your own account.** *Settings → Recent activity on your account*
  shows everyone what they did in the last 30 days, and the changes an
  administrator made to their account. Something there you
  didn't do? Change your password and sign out everywhere else.
- **In the node's log.** Each entry is also a line in the node's log,
  with `msg=audit`, for a log collector.
- **Moving to a new machine** leaves the activity log behind, with the
  old node.
- **For scripts.** `GET /api/audit` and `GET /api/audit.csv`, with an
  administrator's session, take `by`, `area`, `q`, `since` and `until`
  (`2026-12-09` or a full time). Each entry has an `action` code, such as
  `share.add`.

## Alerts

TritonDrive can tell you when something needs you: by email, on your phone
with ntfy, or through a webhook (ADR-0050). An administrator sets it up in
*Settings → Alerts*. There are no Docker settings for it yet.

### What it tells you

TritonDrive checks every minute. Urgent alerts go out within a minute of
it noticing the problem, and again each day until fixed:

- **TritonDrive is locked** after a restart. At *Your network*, only once
  it has asked the Tang servers and they couldn't unlock it.
- **Some files can't be read**: too few copies of their data are left.
- **An account refuses its sign-in**: Google or Microsoft ended
  TritonDrive's access, the Microsoft app's secret expired, or an S3 key
  was replaced.
- **The Microsoft app's secret has expired**, while there are OneDrive
  accounts.
- **The pool's records aren't being saved**: no metadata snapshot reached
  the accounts for 2 hours. Those records are what bring the pool back on
  a new machine.
- **Recent changes are only on this machine**: changes to files, shares or
  users haven't reached the accounts for 10 minutes. If the machine were
  lost, they would be lost too.

Warnings go out once:

- Someone is guessing passwords: an address is blocked, or an account
  refuses new places ([Wrong passwords](#wrong-passwords)).
- An account hasn't answered for 15 minutes, or is full.
- New files can't be saved to a volume: for 10 minutes, too few accounts
  have taken uploads for its protection (see
  [When too few accounts take uploads](#when-too-few-accounts-take-uploads)).
- The pool, or a volume, is 90% full.
- Some data has had fewer copies than it should for an hour.
- A Tang server hasn't answered for 15 minutes, or its keys changed.
- The Microsoft app's secret expires within 14 days.
- A check, repair or clean-up has kept failing for an hour.

When a problem goes, you get "Fixed: …". For 10 minutes after a restart,
problems from before it that haven't shown again stay as they are: an
account shows it refuses its sign-in only once it's used again.

Each message names the pool and links to the page to look at, if
`TD_PUBLIC_URL` is set.

### Where it goes

| Destination | What to fill in | Good to know |
| --- | --- | --- |
| Email | Who to send to, the From address, your mail server, its encryption (STARTTLS on 587, TLS on 465, or none on 25), and a user name and password if it asks | Use an app password if your mail provider has them. Many servers want From to be one of your own addresses |
| ntfy | A topic, and a server if not ntfy.sh | Install the ntfy app and subscribe to the topic. Anyone who knows a topic on ntfy.sh can read it: keep the hard-to-guess one TritonDrive suggests, or run your own server with an access token. Urgent alerts ring at the top priority |
| Webhook | The address, and a format: JSON, Discord or Slack | JSON suits Home Assistant, n8n and the like. Slack's format also works for Mattermost |

- Up to 10 destinations. Tick *Urgent alerts only* for one that shouldn't
  hear about warnings.
- *Send a test* checks a destination before you add it. *Test* in the list
  checks a saved one.
- A message that can't be sent is tried again each minute for half an hour.
  *Sent lately* in Settings shows what went where, and what failed.
- Removing a destination, or pointing it somewhere else, sends one last
  message to the old one first. So nobody can quietly turn alerts off.
- The destinations go with the pool to a new machine. What was sent stays
  with the old one.

The mail password, the ntfy token and the webhook address are kept on this
machine **without encryption**, so a locked TritonDrive can still send.
Anyone with a copy of the disk could read them. Use an app password made
just for this, and a topic or webhook you can replace.

### The JSON format

A webhook set to JSON gets each message as it is:

```json
{
  "kind": "account-refused",
  "subject": "drive-2",
  "title": "Account drive-2 refuses its sign-in",
  "text": "Google refuses TritonDrive's access to it. Sign in to it again on the Accounts page. Until then, the pool works without it, if enough other accounts take uploads.",
  "urgent": true,
  "fixed": false,
  "pool": "family",
  "link": "https://nas.example.com/#/accounts",
  "time": "2026-12-05T10:00:00Z"
}
```

- `kind` is one of `locked`, `files-lost`, `records`, `changes`, `account-refused`,
  `account-unreachable`, `account-full`, `saving-blocked`, `pool-full`,
  `volume-full`, `unprotected`, `tang` and `task`. A test is `test`, and the last message
  to a removed destination `channel-removed`.
- `subject` is the account, volume, protection (for `saving-blocked`),
  Tang server or task, if any.
- A "Fixed:" message has the same `kind` and `subject`, and `fixed` true.

In Home Assistant, make an automation with a *Webhook* trigger, and give
TritonDrive its address, such as
`http://homeassistant.local:8123/api/webhook/<webhook id>`. The automation
reads `{{ trigger.json.title }}` and `{{ trigger.json.text }}`.

## Rebalancing and daily limits

The *Space* card on *Storage pool* shows your data, the room for more, and
what rebalancing would add (ADR-0037). Free space differs from account to
account and changes on its own -- owners keep their own files in the same
accounts -- and data already written stays where it went. When one account
has far more free space than the others, part of it is room no new block
can use: every block needs room in several accounts at once.

- **Rebalance now** moves data between all the pool's accounts until each
  is left with the same free space. The card says how much room it adds,
  how much it moves, and how many days that takes within the accounts'
  daily limits. *Stop* ends it at the next piece.
- **Automatic rebalancing**: tick the accounts it may use, at least two.
  As soon as you tick one, and every hour after, it moves data between
  them when that would add 1 GB of room or more, within a quarter of each
  one's daily limits.
- When an account grows -- its owner bought storage or deleted their own
  files -- *Refresh* on its card shows the Space card the new size at once;
  otherwise TritonDrive looks every five minutes.
- An account in the pool that stops reporting a size -- a Google account
  moved to unlimited storage -- shows on the Space card as having none:
  until it has one, the pool cannot count its room. Set it under the
  account's *Limits*.
- **Daily limits** are set under *Cloud accounts*, *Limits*. Google Drive
  accounts start with Google's: 750 GB of uploads and about 10 TB of
  downloads a day. When an account reaches its upload limit, new data goes
  to the others until midnight UTC. If there aren't enough others for a
  volume's protection, new files to that volume fail until then: see
  [When too few accounts take uploads](#when-too-few-accounts-take-uploads).
  An account that keeps refusing uploads -- its owner's own uploads count
  against Google's limit too -- rests the same way, for up to an hour at a
  time. OneDrive accounts start with no limits:
  Microsoft publishes none for personal accounts, and slows down one that
  sends too much, which TritonDrive waits out. Rebalancing stops at 90% of a limit, keeping the
  rest for your files, and goes on the next UTC day.
- **Traffic**: each account card shows what it moved today, and *Traffic
  history* shows it by day -- uploads and downloads, the part TritonDrive
  moved on its own (repairs, checks, rebalancing, snapshots), and the
  transfer speed.
- TritonDrive keeps the larger of 1 GB and 2% of each account free for its
  owner's files.

## Speed and monitoring

How fast each storage account is, and how fast the pool serves files, is in
the web application (ADR-0017):

- **Cloud accounts**: each card shows the account's download and upload
  speed and response time over the last 5 minutes (or the last hour), a
  one-hour graph, failures and throttling by the provider, and the latest
  speed test. *Test speed* uploads and downloads two 4 MiB test objects and
  deletes them; on a cloud provider that is a little billed traffic.
- **Storage pool**: the pool's read and write speed (cache included), the
  cache hit rate, and a speed column for each member.
- **Overview**: the same in short.

Speeds are bytes moved over the time the requests took, so a quiet account
still shows how fast it is when used. Figures start afresh when the node
restarts; speed tests are kept.

**Reading over slow accounts.** A file read from start to end (a download,
a copy, a video) has its next 16 MiB fetched into the cache in the
background, so a slow account's response time is waited out once, not every
block. Reads that jump around fetch only what they ask for. Folders of
small files are read a pack at a time ([Small files](#small-files)). Both
need the cache. In Prometheus, `tritondrive_cache_events_total` with
`event="ahead_used"` and `event="ahead_unused"` shows how much of what was
fetched ahead was read and how much was evicted unread. A high unused count
means downloads are often stopped early, or the cache is too small for the
number of files read at once.

**Writing to slow accounts.** New files are stored in 16 MiB blocks, a
quarter of the requests of the 4 MiB blocks of files made before
(ADR-0071). Disks and S3 multipart uploads keep 4 MiB blocks, as they are
written in small pieces. A file's blocks go up together, 32 MiB at a
time, so a distant account's response time is waited out once for each
32 MiB, not for each block (ADR-0069). Each account takes so many uploads
at once: 4 at first, more while it takes them, to 16, and half as many
when it says TritonDrive is sending too fast. After that, its uploads are
also kept to a pace a second, half what it took, growing again while it
takes them (ADR-0070). `tritondrive_account_uploads_at_once` and
`tritondrive_account_uploads_per_second` show each account's. Google
Drive takes about two new files a second per account; each piece of a
block is one. On Drive, a big copy is therefore refused now and then, and
saves of small files may slow to about a second meanwhile (see *How long
it takes*, above).

### Prometheus

Set `TD_METRICS_TOKEN` (or `TD_METRICS_TOKEN_FILE`), for example from
`openssl rand -hex 24`, and scrape `/metrics` with it:

```yaml
scrape_configs:
  - job_name: tritondrive
    scheme: https                    # http when Prometheus reaches the node directly
    authorization:
      credentials_file: /etc/prometheus/tritondrive-token
    static_configs:
      - targets: ["nas.example.com"]  # or nas:8080
```

Without a token `/metrics` answers 404; with a wrong one, 401. All names
start with `tritondrive_`:

| Metric | Labels | What |
| --- | --- | --- |
| `account_transfer_speed_bytes_per_second` | `account`, `direction` (down, up), `window` (5m, 1h) | Speed of data requests; 0 without traffic |
| `account_latency_seconds` | `account`, `quantile` (0.5, 0.95), `window` | Response time of small requests |
| `account_speed_test_bytes_per_second`, `account_speed_test_latency_seconds`, `account_speed_test_timestamp_seconds` | `account`, `direction` | Latest speed test |
| `account_requests_total` | `account`, `provider`, `op`, `outcome` (ok, not_found, throttled, error, canceled) | Requests to accounts, each retry counted |
| `account_request_seconds` | `account`, `op` | Request time histogram |
| `account_bytes_total` | `account`, `direction` | Bytes moved |
| `account_stored_bytes`, `account_shards`, `account_available_bytes`, `account_healthy`, `account_draining` | `account` | The pool's use of each account |
| `account_uploads_at_once` | `account` | How many uploads each account takes at once now: 4 to 16, halved when it refuses one for sending too fast (ADR-0069) |
| `account_uploads_per_second` | `account` | How many uploads a second an account is kept to, after it refused some for sending too fast; absent while it is not (ADR-0070) |
| `pool_up`, `pool_blocks`, `pool_logical_bytes`, `pool_degraded_blocks`, `pool_repair_queue_depth` | | Pool state |
| `pool_last_snapshot_timestamp_seconds`, `pool_last_scrub_timestamp_seconds` | `kind` (light, deep) | Maintenance |
| `pool_events_total` | `event` | Degraded writes, reconstructed reads, reads that waited for accounts refusing for rate (`throttled_read`, ADR-0041), corrupt shards, rebuilt and moved shards, unrecoverable blocks; packs written, purged and read whole (`pack_read_whole`), misses that took their piece from a whole read already running (`pack_read_shared`, ADR-0034), and pieces of a lost pack moved to a new one because they still read (`piece_rescued`, ADR-0063) |
| `pool_bytes_total` | `direction` (read, write) | Block traffic through the pool, cache hits included |
| `cache_events_total`, `cache_bytes`, `cache_read_bytes_total` | `event`, `state` | Local cache hits, misses, evictions, flushes; blocks fetched ahead (`prefetched`), kept from a pack read whole (`kept`), then read (`ahead_used`) or evicted unread (`ahead_unused`), and not fetched because 16 fetches were running (`prefetch_skipped`); first reads that fetched only their range (`range_fetched`, ADR-0034); blocks a sync stored that never went up, nothing referring to them any more (`upload_canceled`), and held ones that went up after all (`held_uploaded`, ADR-0035); used, dirty, waiting, held and maximum bytes; bytes read from disk to answer hits |
| `file_commits_total`, `file_blocks_committed_total`, `file_blocks_read_back_total` | `cause`, `kind` | Commits of files' writes by cause -- close, sync, a full buffer, logged writes merged (`merge`), and the protocols' syncs (`nfs-commit`, `nfs-stable`, `flush`, `fsync`, `pause`, `s3-part`) -- the blocks they stored, whole (`full`), a file's last (`tail`), with bytes never written (`partial`) or with written parts over the block's latest version (`patched`), and blocks read back to change part of them (ADR-0035) |
| `write_log_syncs_total`, `write_log_written_bytes_total`, `write_log_fsyncs_total` | | Syncs the write log took instead of re-encrypting blocks, the bytes, and the log's flushes to disk, which syncs arriving together share (ADR-0054) |
| `write_log_merges_total` | `outcome` (ok, failed) | Logged writes merged into files' blocks; a failed merge is tried again |
| `write_log_pending_bytes`, `write_log_disk_bytes` | | Logged bytes not merged yet, on this node's disk alone; the log's size on disk |
| `write_log_recovered_bytes`, `write_log_dropped_records` | | At this start: bytes taken back from the log, and writes to files deleted since, which go nowhere |
| `write_log_lost_blocks_total` | | Blocks a merge couldn't read, lost from the pool; the writes logged to them are dropped |
| `write_log_broken` | | 1 if the log failed and takes no more writes |
| `volume_used_bytes`, `volume_quota_bytes` | `volume`, `profile` | Volumes |
| `save_waits_total`, `save_wait_seconds_total` | `volume`, `outcome` | Saves that waited for the accounts since start-up, saved or failed after 30 seconds, and the time they waited (ADR-0067) |
| `journal_gap_seconds` | | The least time between batches of changes now: 0.1, or 1 to 5 while an account says TritonDrive sends too fast (ADR-0068) |
| `volume_fast_saves` | `volume` | 1 for a volume with faster saves: its saves return before they are in the accounts |
| `node_locked` | | 1 while TritonDrive waits to be unlocked (ADR-0049) |
| `pool_lost_blocks` | | Blocks that can't be rebuilt, which a file or snapshot still uses (ADR-0040) |
| `account_problem` | `account`, `kind` (refused, unreachable) | 1 while an account refuses its sign-in or doesn't answer (ADR-0041) |
| `alerts_total` | `result` (sent, failed) | Alerts sent to a destination, and given up, since start (ADR-0050) |
| `signin_wrong_passwords_total`, `signin_refused_total` | `protocol` (web, webdav, sftp) | Wrong passwords, and sign-ins refused after many, since start (ADR-0057) |
| `signin_blocked_addresses`, `signin_protected_accounts` | | Addresses blocked now, and accounts refusing new places |
| `share_requests_total`, `share_bytes_total` | `share`, `protocol`, `op`, `outcome`, `direction` | WebDAV and SFTP traffic per share (bytes are file content) |
| `http_request_seconds` | `route`, `method`, `code` | Web application API |
| `db_operation_seconds` | `store` (system, namespace, placements), `op` | Database time |

Plus Go's and the process's own (`go_*`, `process_*`). TritonDrive sends
its own [alerts](#alerts); if you use Prometheus's instead, these match
them:

```yaml
groups:
  - name: tritondrive
    rules:
      - alert: TritonDriveLocked
        expr: tritondrive_node_locked == 1
        for: 1m
        labels: {severity: critical}
      - alert: TritonDriveFilesLost
        expr: tritondrive_pool_lost_blocks > 0
        labels: {severity: critical}
      - alert: TritonDriveAccountRefused
        expr: tritondrive_account_problem{kind="refused"} == 1
        labels: {severity: critical}
      - alert: TritonDriveNoSnapshot
        expr: time() - tritondrive_pool_last_snapshot_timestamp_seconds > 2 * 3600
        labels: {severity: critical}
      - alert: TritonDriveAccountUnreachable
        expr: tritondrive_account_problem{kind="unreachable"} == 1
        for: 15m
      - alert: TritonDrivePoolDegraded
        expr: tritondrive_pool_degraded_blocks > 0
        for: 1h
      - alert: TritonDriveWriteBackLost
        expr: increase(tritondrive_cache_events_total{event="lost_dirty"}[1h]) > 0
      - alert: TritonDriveAlertsFailing
        expr: increase(tritondrive_alerts_total{result="failed"}[1h]) > 0
      - alert: TritonDriveWriteLogBroken
        expr: tritondrive_write_log_broken == 1
```

### Profiling

`TD_DEBUG_LISTEN=127.0.0.1:6060` serves Go's profiler and the metrics,
without sign-in, and samples lock contention and blocking while it is on.
Keep it on loopback or a private network. In Docker, set
`TD_DEBUG_LISTEN=:6060` and publish the port to loopback only
(`127.0.0.1:6060:6060`). Then, with Go installed:

```bash
go tool pprof -http=: 'http://127.0.0.1:6060/debug/pprof/profile?seconds=30'   # CPU
go tool pprof -http=: http://127.0.0.1:6060/debug/pprof/heap                   # memory
go tool pprof -http=: http://127.0.0.1:6060/debug/pprof/mutex                  # lock contention
go tool pprof -http=: http://127.0.0.1:6060/debug/pprof/block                  # waiting
curl -o trace.out 'http://127.0.0.1:6060/debug/pprof/trace?seconds=5' && go tool trace trace.out
```

## Layer procedures in code

- Layer 1: `stack.Create`, `stack.Import`, `Drain`, `Rebalance`, `Migrate`,
  `Status`; watch `LostDirty` in cache stats (non-zero means a write-back
  block was lost: an incident).
- Layer 2: rotate the master key from *Settings → Encryption keys*
  (`server.RotateKeys`, ADR-0044); watch `RangeFallbacks` and
  `AuthFailures` (the latter should always be zero).
- Layer 3: `vfs.FS.Reconcile` after an import; `Purge` runs on a schedule.
