# The end-to-end bench

TritonDrive tested the way people use it: real clients over every protocol
it serves, a TritonDrive container built from this checkout, and simulated
cloud accounts -- S3, Google Drive, OneDrive and local disks -- whose conditions and
data can be changed while it runs. [PLAN.md](PLAN.md) is the design and what
comes next.

## Run it

Docker is all it needs. From the repository root:

```bash
make e2e-smoke            # or: sh test/e2e/run.sh smoke
make e2e-files            # or: sh test/e2e/run.sh files
make e2e-speed            # or: sh test/e2e/run.sh speed
make e2e-pool             # or: sh test/e2e/run.sh pool
make e2e-losses           # or: sh test/e2e/run.sh losses
make e2e-recovery         # or: sh test/e2e/run.sh recovery
make e2e-k8s              # or: sh test/e2e/run.sh k8s
make e2e-conformance      # or: sh test/e2e/run.sh conformance
```

- **smoke** builds the images, starts cloudsim and TritonDrive on fresh
  volumes, signs TritonDrive in to every cloud account -- Drive accounts
  through Google's sign-in, OneDrive through Microsoft's, as an
  administrator would -- and runs the
  scenarios from the client container. A few minutes. GitHub Actions runs
  it on every push and pull request, and a push to `master` is released
  only if it passes (`docs/operations/releasing.md`), as with files; the
  other suites but speed run there weekly.
- **files** runs the smoke bench with files used over several protocols at
  once: written or changed over one, and read right, every byte, over the
  others. A few minutes. It runs on every push too.
- **speed** does the same with the speed topology and runs the speed and
  browsing scenarios: large and small files through every client, cold and
  warm, under cloud profiles; fio on the mounts; listing, walking and
  thumbnailing; many clients at once. About an
  hour; `E2E_SCALE=0.05` makes it a few minutes.
- **pool** runs the pool scenarios on the pool topology: rebalancing after
  an account is added or grows, within daily limits, and automatically
  between ticked accounts. About five minutes.
- **losses** runs the loss scenarios on the losses topology: shards
  deleted, corrupted and lost beyond what the profile tolerates, an account
  wiped, down, throttling, full or revoked, and TritonDrive killed while
  clients write. About half an hour.
- **recovery** locks a private volume with a restart, and a sign-in, a
  service account's token or a Tang server opens it; then rotates the
  master key and loses the machine: TritonDrive's data volume is wiped, and
  a new one imports the pool from the clouds with a recovery key made
  before the rotation. About fifteen minutes.
- **k8s** runs TritonDrive's CSI driver (ADR-0047) in a kind cluster of
  one node, on the bench network: a pod's private volume through a restart
  of TritonDrive, and tokens refused. Each scenario makes its own cluster
  and deletes it. About ten minutes.
- **conformance** runs TritonDrive's own S3, Google Drive and OneDrive
  drivers against cloudsim: the backend contract suite every driver
  passes, Google's and Microsoft's sign-in, and how each driver reports
  each of cloudsim's faults (`TestCloudsim` in
  `src/internal/blockstore/backend/s3`, `.../gdrive` and `.../onedrive`).

Each run writes a report to `test/e2e/reports/<time>-<suite>/`:

- `summary.md`, written again after each scenario, so a run stopped part
  way keeps what it measured: each scenario, passed or failed, with its times and speeds,
  how long its files took to read whole through the web app, and what each
  cloud account served: requests, bytes up and down, what it stores, the
  faults it injected. Speed scenarios list each measure -- a write, a cold
  read -- with MiB/s, files a second, each file's p50, p95 and p99 where
  the runner times them one by one, and the clouds' requests and bytes
  during it. Deletes are counted apart from the other requests: TritonDrive
  deletes released blocks in the background, an hour after, so the deletes
  during a measure are seldom its own
- `results.json`: the same, for tools
- `baseline.json`: each measure's figures, the form `baselines/` keeps
- `tritond-metrics.txt`: TritonDrive's `/metrics` at the end of the run
- `logs/`: the runner's, TritonDrive's and cloudsim's output
- `bench.json`: the run's generated passwords and keys, kept nowhere else.
  Reports are not committed.

Speeds are for comparing runs on one machine, not production figures: every
container shares one Docker host. Only a wrong byte, a lost file or an
error fails a run, not a slow one.

Options:

```bash
E2E_PATTERN=NFS sh test/e2e/run.sh        # only scenarios matching NFS
E2E_SKIP=SMB sh test/e2e/run.sh speed     # all but those matching SMB
E2E_SKIPS=fail sh test/e2e/run.sh         # fail when a scenario skips itself, as in CI
E2E_SCALE=0.05 sh test/e2e/run.sh speed   # files and counts at 5%, for a quick run
E2E_KEEP=1 sh test/e2e/run.sh             # leave the bench running afterwards
E2E_NFS_DELEGATIONS=off sh test/e2e/run.sh files  # without NFSv4 read delegations, to compare
E2E_WRITE_LOG=off sh test/e2e/run.sh speed        # without the write log for small synced writes, to compare
E2E_TOPOLOGY=mine sh test/e2e/run.sh      # topologies/mine.yaml instead of the suite's
E2E_SUBNET=10.99.0.0/24 sh test/e2e/run.sh  # if 172.30.231.0/24 is taken
```

## cloudsim

cloudsim simulates the cloud accounts of a topology file
(`topologies/*.yaml`):

```yaml
accounts:
  - kind: drive          # Google Drive
    count: 2
    quota: 15GiB
    token_lifetime: 1m   # access tokens; short ones make TritonDrive refresh
    conditions: { latency: 80ms, jitter: 20ms, up: 20Mbit, down: 100Mbit }
  - kind: s3
    count: 3
    size: 1TiB           # the most TritonDrive may store in each
    conditions: { latency: 40ms }
  - kind: onedrive       # OneDrive, personal accounts
    count: 1
    quota: 1TiB          # reported to TritonDrive, as Microsoft does
    token_lifetime: 1m
  - kind: disk           # a folder for TritonDrive's folder provider
    count: 2
```

Accounts are named for their kind and number (`s3-1`, `drive-2`, `onedrive-1`, `disk-1`);
their keys and tokens follow from the name, so they are the same every run.
A group marked `spare: true` is registered in TritonDrive but left out of
the bench's pool, for a scenario to add. `size` is what the bench tells
TritonDrive it may store in each account when it adds it: S3 accounts and
Drive accounts without a `quota` report no size, and TritonDrive adds them
to a pool only with one (ADR-0038).

- **S3**: one embedded versitygw (ADR-0032) on its file-system backend, each
  account a bucket and an access key, every object a plain file. A proxy in
  front applies the faults and keeps each object's previous version.
- **Google Drive**: Drive v3 as TritonDrive uses it (about, files in the
  `appDataFolder`, multipart, media and resumable uploads, ranged
  downloads, list pages) and Google's OAuth (sign-in, code exchange, refresh,
  access tokens that expire), written here. It answers on 443 for
  `accounts.google.com`, `oauth2.googleapis.com` and `www.googleapis.com`,
  which the compose file points at it, with a certificate from a test CA it
  makes; its certificate is in the `certs` volume, which TritonDrive and the
  client trust through `SSL_CERT_DIR`. TritonDrive talks to it exactly as to
  Google, by Google's names. The sign-in signs in as the account
  `login_hint` names, or shows the accounts to choose from.
- **OneDrive**: Microsoft Graph as TritonDrive uses it (the drive's quota,
  the app's folder and its children, one-request uploads, upload sessions,
  download addresses that take a range, `permanentDelete`, a recycle bin
  that counts against the account's space) and Microsoft's sign-in for
  one app registered for personal accounts, on the same listener, for
  `login.microsoftonline.com`, `graph.microsoft.com`, `api.onedrive.com`
  and `my.microsoftpersonalcontent.com`. As Microsoft does, it gives a new
  refresh token at every refresh; the old ones work until they lapse,
  which a control call makes them do at once. The app's client secret can
  be replaced: the old one is then refused as expired (`AADSTS7000222`).
- **Disks**: folders on a volume TritonDrive mounts too. TritonDrive reaches
  them without cloudsim, so only data faults apply.

**Conditions** apply to every request an account gets, and change at any
moment:

| Condition | What it does |
| --- | --- |
| `latency`, `jitter` | each request waits latency, give or take jitter |
| `up`, `down` | bandwidth a second, shared by the account's requests (`20Mbit`, `5MB`) |
| `errors` | the share of requests answered with a server error (S3's InternalError, Drive's internalError) |
| `throttle`, `retry_after` | the share answered as throttled (S3's SlowDown; Drive's 403 userRateLimitExceeded or 429 rateLimitExceeded), with Retry-After if set |
| `resets` | the share whose connection breaks halfway through the upload or download |
| `hangs` | the share never answered, until the client gives up |
| `rpm` | requests a minute before throttling the rest of the minute |
| `quota` | storage before writes are refused as full (XMinioStorageFull, storageQuotaExceeded) |
| `daily_upload` | uploads a day before new ones are refused, as Drive's 750 GB a day (403 userRateLimitExceeded) |
| `recycle_only` | a OneDrive account refuses `permanentDelete`: what is deleted goes to its recycle bin, which counts against its space |

Google's token endpoint takes only an account's latency and state, not the
error and throttle rates.

**State**: an *outage* (connections refused, requests hung, or answered as
unavailable) until it ends, and *revoked* credentials: S3's
InvalidAccessKeyId, until lifted, as a key made inactive and active again;
Drive's invalid_grant on refresh and 401 on its tokens, for good, as
Google's are -- lifting it gives nothing back, and only a new sign-in gives
the account a new refresh token; OneDrive's the same, as when the owner
removes the app's access at Microsoft. An S3 account's key can be replaced
(`POST /accounts/{name}/keys`): the old one is unknown from then on, and
the new one reaches the same bucket.

**Data faults** act on the stored files, silently -- objects keep their
times: *delete*, *corrupt* (16 bytes flipped mid-object), *truncate* (the
second half gone), *stale* (the previous version back), *wipe*. They pick
all objects, a count or a percentage, by key prefix and write time, at
random or with a seed for the same pick each time.

The command, from the host while the bench runs (`E2E_KEEP=1`):

```bash
dc="docker compose -f test/e2e/compose.yaml exec cloudsim cloudsim"
$dc accounts                                   # state, conditions, traffic, data
$dc set drive-2 latency=500ms jitter=100ms     # change some conditions; the rest stay
$dc set s3 errors=5% throttle=0.1 retry_after=2s   # a kind, or all
$dc clear all                                  # back to the topology's
$dc outage s3-1 2m hang                        # refuse (default), hang or error
$dc outage s3-1 off
$dc revoke drive-1 ; $dc unrevoke drive-1
$dc lapse onedrive-1                           # its refresh tokens issued so far lapse
$dc corrupt s3-2 5 seed=7                      # 5 objects, the same 5 each time
$dc delete drive-1 10% prefix=blocks/ since=10m
$dc wipe disk-2
$dc google                                     # the OAuth client TritonDrive uses
$dc microsoft                                  # the Microsoft app, its secret and when it expires
$dc new-secret                                 # the app's secret expires; it gets a new one
$dc set onedrive-1 recycle_only=true           # deletes go to the recycle bin
```

The control API behind it is on port 9101 (`cloudsim/control.go` lists its
routes), with Prometheus metrics at `/metrics`: requests, deletes among them, bytes, objects
and bytes stored, faults by kind, and whether each account is up.

## What runs

| Container | What it is |
| --- | --- |
| `tritond` | The `runtime-smb` image built from this checkout: SMB, NFS (4.2, 4.1, 3), WebDAV, SFTP, S3, disks over NVMe/TCP and the web app, on a fresh data volume |
| `cloudsim` | The simulated accounts: S3 on 9100, Google and Microsoft on 443, the control API on 9101 |
| `client` | Debian with the kernel's SMB and NFS clients, smbclient, davfs2, curl, OpenSSH's sftp, the AWS CLI, rclone, fio, rsync, nvme-cli for the kernel's NVMe/TCP client; privileged, for mounts, with an init to reap what mounts leave behind. It runs the scenarios with Go, and has Docker's socket to restart TritonDrive |
| `conformance` | TritonDrive's development image, running its drivers' tests against cloudsim |
| `tang` | Debian's tang on port 80 (recovery suite), its keys made at its first start; the runner stops and starts it, and runs `tang-show-keys` and `tangd-rotate-keys` in it with Docker's command line |
| `csi` | The CSI driver's image built from this checkout (k8s suite): never started here, but loaded into the kind cluster |
| `tritondrive-e2e-k8s-control-plane` | The k8s suite's kind node, made by the runner with kind and Docker's command line, which the client has: Kubernetes 1.37 on the bench network, running the driver with `deployments/kubernetes`'s manifests, which the client mounts |

The runner sets TritonDrive up through its API, as an administrator would:
the Google OAuth client and the Microsoft app cloudsim accepts, every
cloudsim account (Drive and OneDrive accounts through the sign-in,
following Google's or Microsoft's redirect back to TritonDrive), a pool over all but the spare ones, a volume with the `parity` profile, a
share user with an SMB password and an S3 key, and a share they may write,
which NFS clients on the bench network may use too.

For a cold read the runner restarts TritonDrive with an empty cache, as
an administrator could: once nothing waits on TritonDrive's disk to go up,
it stops the `tritond` container through Docker's socket, empties
`/var/lib/tritondrive/cache` with a throwaway container of the same image,
and starts it again. The losses suite kills it instead, with no shutdown,
and the recovery suite empties its whole data directory, as on a new
machine. It touches only the bench
project's containers and volumes.

Some scenarios check TritonDrive's alerts (ADR-0050). The runner starts a
webhook inside the client container, on its address on the bench network,
and adds it through the API as an alert destination in the JSON format. A
scenario waits for the alerts it expects and records how long each took to
arrive, from the moment it caused the problem. It first sends a test alert,
to record the delivery time on its own. The destination is removed at the
scenario's end, after its last message.

## The scenarios

`scenarios/` holds them, as Go tests with literal names.

**Smoke** (`smoke_test.go`): each client writes the same files -- 4 MiB,
1 MiB, twenty of 16 KiB, an empty one, and one whose name has a space --
reads them back, and every byte is checked. The web app's API reads them
too, so they are known to be in TritonDrive and not only in the client's
cache. Mounts are unmounted between writing and reading.

| Scenario | Client |
| --- | --- |
| `TestSmokeWebApp` | The web app's file API |
| `TestSmokeWebAppUser` | The web app's file browser as the share user uses it, signed in with their own password (ADR-0051) |
| `TestSmokeWebDAVCurl` | curl: MKCOL, PUT, GET |
| `TestSmokeSFTPOpenSSH` | OpenSSH's sftp |
| `TestSmokeSMBKernel` | `mount -t cifs`, SMB 3.1.1, encrypted |
| `TestSmokeSMBClient` | smbclient, encrypted |
| `TestSmokeNFS42Kernel`, `TestSmokeNFS41Kernel`, `TestSmokeNFS3Kernel` | `mount -t nfs` at each version |
| `TestSmokeS3AWSCLI` | The AWS CLI |
| `TestSmokeS3Rclone` | rclone's S3 backend |
| `TestSmokeNVMeKernel` | A disk (ADR-0056) connected with `nvme connect`, formatted ext4 and mounted. Its files are on the disk alone, so the web app can't read them; unmounting leaves nothing cached, so they are read back from TritonDrive |
| `TestSmokeDataReachesTheClouds` | Once nothing waits to go up, every account holds data, by TritonDrive's count and cloudsim's, and every S3, Drive and OneDrive account answered TritonDrive |
| `TestSmokeDailyUploadCap` (`limits_test.go`, runs first) | A Drive account capped in cloudsim, as Google caps a day's uploads: TritonDrive rests it, writes go on, and once the cap lifts it takes data again with every block whole (ADR-0037) |
| `TestSmokeDailyUploadLimit` (`limits_test.go`) | A Drive account given a daily upload limit in TritonDrive, 16 MiB over what it took today: it rests until midnight UTC before its cloud refuses anything, takes nothing while it rests as writes go on, and raising the limit ends the rest at once |
| `TestSmokeAccountsHaveASize` (`sizes_test.go`) | Every account in the pool has a size: the disks and the OneDrive account report theirs, and the S3 and Drive accounts, which report none, carry the topology's. Adding an S3 account without one, and clearing one's size, are refused (ADR-0038) |
| `TestSmokeSMBShareAfterUserDeleted` (`smb_test.go`) | A user with an SMB password deleted and a share made straight after, three times: another user mounts each new share over SMB within 10 s, and reads the file in it. Samba must hear of a change made while it is told of the one before |
| `TestSmokeSMBShareMadeWhileConnected` (`smb_test.go`) | With one share mounted over SMB, another made for the same user mounts within 10 s on the connection the client has, and its file reads; the first mount works on |
| `TestSmokeVolumeRenamed` (`rename_test.go`) | A volume renamed (ADR-0052) while its share is in use: a WebDAV lock held, an SMB file open half written, an NFS 4.2 mount. The WebDAV lock still holds -- 423 without its token, written with it -- the SMB file finishes whole, both mounts read every file, the web app finds them under the new name, and the old name makes a new volume |
| `TestSmokeWebAppUserRules` (`users_test.go`) | A user of its own who isn't an administrator (ADR-0051): the administrators' routes refused; a read-only share read whole, every change refused; their password changed while their private volume is locked -- the old one refused in the web app and over WebDAV, the volume still locked -- then the volume opened with the new one, its file whole |
| `TestSmokeSignInBlocksAnAddress` (`signins_test.go`) | Ten wrong passwords from one address, each for another name (ADR-0057): the address is refused even with the right password, in the web app (429 `too_many`) and over WebDAV (429, `Retry-After` about an hour); elsewhere the password works; Settings shows the block, and *Unblock* ends it. Then over SFTP from the client's own address: signed in there once, ten wrong passwords block the address but not the account, and *Unblock* lets the right password in |
| `TestSmokeSignInProtectsAnAccount` (`signins_test.go`) | Ten wrong passwords for one account, each from another address: a new place is refused with the right password, in the web app and over WebDAV; the address it signed in from, in another browser, and its browser at another address, still sign in; no address is blocked; *Lift* lets a new place in |
| `TestSmokeSecondStepSignIn` (`secondstep_test.go`) | A user adds an authenticator app (ADR-0058), the runner being the app: a QR code and ten recovery codes, and the users list shows the step. A new browser's password alone doesn't sign in; a wrong code is refused, the app's signs in. A recovery code works once. Five wrong codes ask for the password again. An administrator turns the step off: the password alone signs in |
| `TestSmokeSecondStepAppPasswords` (`secondstep_test.go`) | Before the step, the user's password and an app password both sign in over WebDAV and SFTP. With the step on, only the app password does; it doesn't sign in to the web app; the list shows when and where it was used. Deleted, WebDAV and SFTP refuse it at once |
| `TestSmokeSecondStepRequired` (`secondstep_test.go`) | An administrator requires a step of everyone: a user without one adds it right after their password -- the QR code, the first code, ten recovery codes -- and can't turn it off. With the requirement off they keep it |
| `TestSmokeSignInSessions` (`signins_test.go`) | Signed in on a laptop (IPv4, Firefox) and a phone (IPv6, Safari): the list shows both with their address and browser; the laptop signs the phone out, then every other browser; an administrator signs the user out everywhere |
| `TestSmokeAuditLog` (`audit_test.go`) | An administrator adds a user and a share for them; the user signs in from a browser and changes their password (ADR-0059). The activity log shows each, the newest first, with who, the address, how and the browser, and who may use the share; the CSV download has the same rows and no password. The user sees their own account's activity, not the share, and can't read the log |
| `TestSmokeTrashAndRestore` (`files_test.go`) | The web app's file browser (ADR-0060): an upload over a file is refused (409 `exists`), then replaces it or keeps both. Deleted, a file leaves WebDAV's listing for the trash, with the replaced one; restored, each is back, the second as "report (3).txt", as WebDAV reads them. The share's user sees what an administrator deleted in the share, not who; restores a folder with its file; deletes a file forever |
| `TestSmokeUploadResumed` (`files_test.go`) | A 20 MiB file in 8 MiB pieces: a piece sent twice is refused (409 `offset`), finishing early too (409 `incomplete`). The connection drops 3 MiB into a piece; the upload says what it kept and goes on from there. WebDAV reads every byte sent. A cancelled upload is gone |
| `TestSmokePublicLinks` (`links_test.go`) | Public links (ADR-0061): off, none is made; on, none in a share that doesn't allow them. The share's user links a folder: someone with no account lists it, downloads a file in two ranges and the folder as a zip, byte for byte, and the downloads are counted; nothing changes through it. An administrator links a file with a password: refused without it and with a wrong one, sent with it, to that browser only. The link's page isn't indexed. It expires; links off stop it, on bring it back; a file in the trash and a removed link open nothing |
| `TestSmokeS3BucketsMade` (`buckets_test.go`) | Buckets made over S3 (ADR-0072): refused until an administrator picks a volume, and for a user they don't let. The AWS CLI and rclone each make one: a share on a new folder, its maker's alone. A name taken, by them or another user, a folder already there and a bad name are refused. Only the maker deletes a bucket, and only empty, its folder with it; a share made on the Shares page isn't its user's to delete. The activity log has each |
| `TestSmokeS3TagsAndCORS` (`buckets_test.go`) | An object's tags (ADR-0072), given with an upload and a multipart upload, counted, replaced and deleted; copies keep them or take their own; a change over WebDAV keeps them, an S3 write doesn't; a read-only user neither reads nor changes them. A bucket's tags and CORS rules are its maker's to change, not another writer's, and stay through a change on the Shares page. A web page's preflight is answered as the rules say, and the page reads a presigned address |
| `TestSmokeS3Versioning` (`versions_test.go`) | A bucket's versions (ADR-0073): an object written over keeps the version before it, and one deleted leaves a delete marker and is gone from the web app. The versions are listed, and an old one reads byte for byte. Deleting the marker brings the object back; copying an old version over it restores that one. A change over WebDAV or SMB keeps no version and leaves the older ones as they were. The bucket is deleted only once its versions are |
| `TestSmokeS3ObjectLock` (`versions_test.go`) | Object Lock (ADR-0074): a file with a governance retention and one with a legal hold read right over SMB, NFS 4.2, NFS 3, WebDAV, SFTP and the web app, and can't be written, renamed or deleted there, nor by an administrator, nor their folder deleted; a file beside them can. Over S3 a locked version isn't deleted, and writing its key adds a version. A hold released, a retention ended and one an administrator lifts let the file go |
| `TestSmokeS3ObjectLockAdmin` (`versions_test.go`) | What an administrator can do about locks (ADR-0074), on a volume of its own. Over S3 a governance retention isn't shortened or bypassed, and lengthens; only an administrator lifts it, and a legal hold stays. A snapshot is restored beside a locked file, not over it, its folder or its volume. A compliance retention isn't lifted, shortened or made governance, and keeps the bucket from being deleted or leading elsewhere; the file's folder moved out, it keeps the volume, until it ends 45 s on |
| `TestSmokeS3BucketPolicy` (`policies_test.go`) | Bucket policies (ADR-0076), set by a bucket's maker, not another writer; ones naming nobody, an access key or another bucket are refused. A policy keeps a writer from deleting, one by one or many at once, everyone from a folder, by presigned address and copy too, and everyone outside a network or without HTTPS; the maker can still remove it. One that allows lets a reader read tags, and nobody do more than their share. WebDAV takes no notice of it, and it stays through a change on the Shares page |
| `TestSmokeS3PublicBucket` (`policies_test.go`) | A bucket anyone reads (ADR-0076): refused until an administrator turns public buckets on, and for more than reading. With no key, what the policy allows reads byte for byte, whole, in part and with the AWS CLI; the rest, listing, writing, deleting and other buckets are refused. It reads as who set the policy: with their access gone it stops, and with the switch off at once |
| `TestSmokeCopiesShareBlocks` (`copies_test.go`) | Copies (ADR-0062): a 24 MiB file in the clouds is copied by the web app as an administrator and as the share's user, with WebDAV's `COPY` and with S3's `CopyObject`, and a folder once. The clouds take next to nothing for 100 MiB of copies (cloudsim's counters); every copy reads back over WebDAV; a copy changed leaves the file as it was |
| `TestSmokeCopyToVolume` (`copies_test.go`) | A folder copied to another volume in the background ends done, with every file and byte counted, and reads back byte for byte over WebDAV from that volume's share |
| `TestSmokeThumbnails` (`copies_test.go`) | Thumbnails of a JPEG and a PNG at most 256 pixels a side, in their shape, for an administrator and the share's user; none for a text file (404 `no_thumbnail`); a picture changed gets a new one |
| `TestSmokeZipDownload` (`files_test.go`) | A folder uploaded as the web app does one, with an empty folder, downloads as one zip: every file byte for byte, stored, the empty folder there. A zip of two entries has those only |
| `TestSmokeSearchByName` (`files_test.go`) | Search by name below a folder: every word, any case, files and folders, each with its folder; the share's user sees the share's paths |
| `TestSmokeWebDAVTopLevel` (`toplevel_test.go`) | All shares in one place (ADR-0064): curl's PROPFIND at `/dav/` and at `/dav`, with no redirect, and rclone given `/dav` as its address list the bench's two shares; rclone lists the share through it as through the share's own address; rclone's `mkdir` there and a PROPFIND with `Depth: infinity` are refused |
| `TestSmokeTrafficMatchesTheClouds` (`traffic_test.go`, runs last) | 128 MiB written, then read back cold after a restart: each S3, Drive and OneDrive account's traffic today, by TritonDrive's count, is what cloudsim counted, within 1% and 8 KiB a request, and outlives the restart |

**Sign-in protection** (`signins_test.go`; ADR-0057). The runner is the
proxy in front of TritonDrive: `compose.yaml` trusts the bench network
(`TD_TRUSTED_PROXIES`), and the runner says in `X-Forwarded-For` which
address each sign-in comes from. Those are documentation addresses
(RFC 5737, RFC 3849), so a block stops no other scenario. Only the SFTP
part blocks the client's own address, and unblocks it before it ends;
each scenario lifts what it caused when it ends, failed or not.

**A second sign-in step** (`secondstep_test.go`; ADR-0058). The runner
is the person's authenticator app: `runner.App` makes the codes from the
secret TritonDrive gives. A code is taken once, so the app waits for the
next 30 seconds when it used both it can. Requiring a step of everyone
doesn't sign anyone out, so the bench's own sessions go on; the scenario
sets it back to nobody when it ends.

**The activity log** (`audit_test.go`; ADR-0059) keeps a year, so the
scenario reads only the entries made since it started: earlier runs'
are left out.

**The file browser** (`files_test.go`; ADR-0060) works in folders of its
own in the bench share, as the administrator and as the share's user.
Each scenario checks what the web app did from another side: over
WebDAV, or byte for byte against what it sent.

**Buckets made over S3** (`buckets_test.go`; ADR-0072) go in a folder of
the bench volume apart from its shares. Each scenario makes its own users,
with S3 keys of their own, and removes them, its buckets and the setting
when done. The versions and Object Lock scenarios (`versions_test.go`) and
the policies' (`policies_test.go`) do the same; the latter turn public
buckets on, and off again. Nobody can lift a compliance retention, so only
`TestSmokeS3ObjectLockAdmin` sets one, of 45 s, on a volume of its own,
and waits it out.

**Public links** (`links_test.go`; ADR-0061) make a share of their own and
turn links on, and turn them off and remove the share when done. The
visitor is a client with no session and its own cookies.

**Disks** (`disks_test.go`; ADR-0056) go through Linux's own NVMe/TCP
client: nvme-cli in the client container and the `nvme-tcp` module in the
Docker host's kernel, which every container shares. They skip unless it
is loaded, and the report lists them as skipped; it is not loaded for you.
With `E2E_SKIPS=fail`, as in CI, a skip fails the run. On Docker Desktop:

```bash
docker run --rm --privileged -v /lib/modules:/lib/modules:ro alpine modprobe nvme-tcp
```

Each disk is made for the client container's NVMe name on the bench
network, and disconnected and deleted when its scenario ends. Its device
node is made in the scenario's own folder: a container's `/dev` does not
get devices made after it started. Linux can't reconnect a disk by
itself from the client container: it reconnects from its own network,
which doesn't reach the bench's, so the scenarios connect again
themselves. The smoke, speed and recovery tables list disks'
scenarios too; one more is in the smoke suite:

| Scenario | What |
| --- | --- |
| `TestSmokeDiskOneMachineAtATime` | While the client uses a disk, TritonDrive says which machine, from where, with how many queues; another machine the disk lists is refused by TritonDrive (asked through `/dev/nvme-fabrics`, as nvme-cli refuses a second connection to one disk itself); deleting the disk answers 409. Once the first disconnects, the other connects; taken off the disk's list, it is let go of within seconds |

**Pool** (`pool_test.go`, topology `pool.yaml`: four Drive accounts of
4 GiB, which report their size as Google does, so TritonDrive keeps the
owner's reserve of 1 GiB free on each; a spare of 12 GiB; and a spare
OneDrive account of 4 GiB). Each scenario
writes its own files, makes its own room to gain, works from the pool's
figures as it finds them, reads its files back cold at the end, and checks
every byte. Its measures are the write, each run and the cold read, with the
clouds' bytes.

| Scenario | What |
| --- | --- |
| `TestPoolRebalanceAfterAddingAnAccount` | 2 GiB written, then the spare added. *Rebalance now* moves about what the estimate said, the room grows to the estimate, the clouds under their target hold that much more and the others that much less, no block is degraded, and a second run has nothing to move. The account stays in the pool |
| `TestPoolRebalanceAfterAnAccountGrows` | 1 GiB written, then `drive-1` grown by 8 GiB in cloudsim and refreshed: TritonDrive sees the size at once, and *Rebalance now* is checked as above. The account shrinks back by 8 GiB afterwards, keeping what it took |
| `TestPoolRebalancePausesAtDailyLimits` | `drive-2` grown, and each account to be filled given a daily upload limit that lets half its share through today: the run pauses until midnight UTC at 90% of each limit, no account rests, and raising the limits lets it go on at once and finish |
| `TestPoolProtectionChangeThenAnAccountWiped` | A volume of a single copy -- 256 MiB of large files and 2 MiB of small ones -- changed to Mirror (ADR-0052): the card shows the move, which uploads the volume twice, once, and keeps the old copies. Then `drive-1` wiped: every file reads, and repair rebuilds what was there |
| `TestPoolProtectionChangeThroughARestart` | The same, changed with every account's uploads slowed to 40 Mbit/s, and TritonDrive killed a quarter of the way through: after the restart the card shows the move from where it was, and with the clouds fast again it ends, having uploaded the volume at Mirror about once |
| `TestPoolProtectionChangePausesAtDailyLimits` | The same, on accounts whose daily limits let half the move through today: it pauses until midnight UTC at 90% of each limit, no account rests, and raising the limits lets it go on at once and finish |
| `TestPoolAutoRebalance` | `drive-3` grown, and `drive-1`, `drive-4` and `drive-3` ticked: an automatic run starts within a minute of the ticks, not on the hour, moves data only between the ticked accounts' clouds, and adds at least the 1 GiB of room it waits for |
| `TestPoolOneDriveDeletesLeaveNoRecycleBin` (runs last) | The spare OneDrive account added, 256 MiB written, some of whose shards it takes, and the account drained: what TritonDrive moves off it is deleted for good, so its recycle bin stays empty, by cloudsim's count and on the account's card. Again with OneDrive refusing permanent deletes (`recycle_only`): the bin holds at least what was moved off, and the card says as much once the account is refreshed (ADR-0053). The account leaves the pool each time, and every file reads back |

**Speed** (`speed_test.go`, topology `speed.yaml`: four S3 and three Drive
accounts at 5 ms, no disks, so the clouds' conditions show in every read).
Each scenario writes, sees how long until nothing waits to go up -- small
blocks wait for their pack -- restarts TritonDrive with an empty cache,
reads cold, then reads again warm, and checks every byte of each read.
The thirteen clients are the web app's API; WebDAV with curl, davfs2 and
rclone; SFTP with OpenSSH and rclone; SMB with the kernel and smbclient;
NFS 4.2, 4.1 and 3 with the kernel; S3 with the AWS CLI and rclone.

| Scenarios | What |
| --- | --- |
| `TestSpeedLargeFile<Client>`, thirteen | A 1 GiB file |
| `TestSpeedSmallFiles<Client>`, thirteen | 10,000 files of 20 KiB: files a second, and each file's time where the runner moves them one by one (mounts, the web app, curl) |
| `TestSpeedRegionalNFS42Kernel`, `TestSpeedFarNFS42Kernel`, `TestSpeedCappedNFS42Kernel` | The 1 GiB file and 2,000 small files with every cloud account 50 ms away, 200 ms away, or 50 ms away with 20 Mbit/s up and 100 Mbit/s down each |
| `TestSpeedFio<Mount>`: SMB kernel, NFS 4.2, 4.1, 3, NVMe kernel (ext4 on a disk) | fio, direct I/O: sequential 1 MiB writes and reads, random 4 KiB reads, random 4 KiB reads and writes mixed 70/30, 30 s each |
| `TestSpeedManyClients` | NFS 4.2 and 3, SMB, davfs2, S3 (rclone) and the web app at once, four files at a time each: each one's speed and all together, writing and then reading cold |
| `TestSpeedLargeFileSMBKernelUncached`, `TestSpeedFioSMBKernelUncached` | The 1 GiB file and fio over SMB on the `crossed` share, which SMB clients may not cache, as new shares are (ADR-0036): what turning caching off costs, beside the main share's figures |

The main share lets SMB clients cache, as shares did before ADR-0036, so
its SMB figures compare with earlier runs'.

**Files over several protocols** (`across_test.go`, the files suite).

| Scenarios | What |
| --- | --- |
| `TestAcrossFrom<Client>`: the web app, WebDAV curl, SFTP, SMB kernel, NFS 4.2, S3 curl | A file written with one, then written again, and how long until each of the other five reads it whole. SMB and NFS readers keep the folder mounted and listed, as an open folder window does. They use the `crossed` share, which SMB clients may not cache, as an administrator sets up a share edited over several protocols at once (ADR-0028) |
| `TestAcrossRereadNFS42Kernel`, `...NFS3Kernel`, `...SMBKernel` | 200 files of 20 KiB written over the web app, then read four times on one mount kept mounted; half changed over the web app, and all read again, every byte checked. NFS 4.2 reads them again under read delegations, without asking (ADR-0043); a run with `E2E_NFS_DELEGATIONS=off` has it without, to compare. NFSv3 has no delegations; SMB clients cache under leases on this share |

**Browsing** (`browse_test.go`, the speed suite's bench). The folders listed and
walked are empty files, made once a run through NFS and shared; a marker
under `browse/made` says a folder is complete.

| Scenarios | What |
| --- | --- |
| `TestBrowseListings<Client>`, the thirteen, and `TestBrowseListingsWebAppUser` | Folders of 100, 1,000 and 10,000 files listed, from a fresh mount for a mount, with each file's details as a file browser asks |
| `TestBrowseTreeWalkNFS42Kernel`, `...NFS3Kernel`, `...SMBKernel` | 100 folders of 1,000 files: `find`, `ls -lR`, `rsync --dry-run` |
| `TestBrowseThumbnails<Client>`: NFS 4.2, SMB kernel, WebDAV curl, S3 curl, the web app | The first 64 KiB of 300 photos of 3 MiB, cold, again and a third time: a first read fetches only the frames it needs and keeps nothing, a second fetches and keeps the block (ADR-0034) |

On the `bench` share, where SMB clients may cache, Linux's SMB client never
sees a file changed over another protocol while it reads the file again
within a second: it keeps a closed file's handle a second (`closetimeo`),
and with it the lease and the old content. A read right after the change
can also get the old content from Samba, before the mount drops the
kernel's cache, and keep it.

**Losses** (`losses_test.go`, topology `losses.yaml`: three S3 accounts,
two Drive accounts, a OneDrive account and two disks, the volume on the `parity` profile, two data
shards and one parity, each on another account). Each scenario starts once
the pool is healthy -- what the one before it did repaired -- and reads
back, cold, a data set written once: 300 files of 20 KiB, 20 of 3 MiB and
two of 64 MiB. A file read back is right, failed with an error, or wrong;
a wrong one fails the run whatever the scenario. Cleanups lift what a
scenario did to the clouds without waiting; the next scenario waits.

| Scenario | What |
| --- | --- |
| `TestLossShardsWithinTolerance` | Half of `s3-1`'s shards deleted: every file reads, more slowly; a light scrub finds the rest, the repairs write them back, and a deep scrub then finds nothing |
| `TestLossAccountWiped` | `drive-1` loses everything, superblock and snapshots too: every file reads, and repair puts the pool's data back on it |
| `TestLossCorruptedBytes` | A third of `s3-2`'s shards with bytes flipped and a sixth cut short, their times kept: every file reads right; light and deep scrubs find them, and a second deep scrub nothing |
| `TestLossAccountDownDuringUploads` | `s3-2` takes requests and answers nothing while 40 files are written: the writes take at most a no-answer wait (20 s, ADR-0041) longer, and the pool page says within a minute that it does not answer. Back, nothing is left degraded |
| `TestLossThrottlingStorm` | Half of every account's requests throttled, Retry-After 1 s, while files are written and the data set read: no client sees an error. Measured: how much slower |
| `TestLossAccountFull` | `s3-3` refuses writes as full: files go to the others, and the pool page says `s3-3` is full |
| `TestLossDriveCredentialsRevoked`, `TestLossS3CredentialsRevoked` | `drive-2`'s grant revoked, or `s3-1`'s key replaced: the data set reads, files are written to the others, and the pool page says within a minute that the account refuses its credentials; refreshing it does not end that. Signed in again as another Google account, or given the new key mistyped: refused, nothing changed. Signed in again as itself, or given the new key (ADR-0042): healthy at once, the files written meanwhile read, and it takes new data. The webhook gets "Account … refuses its sign-in", urgent, measured from the revocation, then "Fixed: Account … works again", measured from the new credentials (ADR-0050) |
| `TestLossOneDriveSignInRevoked` | `onedrive-1`'s refresh tokens revoked, as when its owner removes the app's access at Microsoft: checked as `TestLossDriveCredentialsRevoked` -- the data set reads, files go to the others, the pool page says Microsoft refuses it, a refresh doesn't end it; signed in again as itself, the address TritonDrive suggests, it is healthy at once, the files written meanwhile read, and it takes new data. The webhook gets the urgent alert, then "Fixed:" (ADR-0053) |
| `TestLossMicrosoftClientSecretExpired` | The Microsoft app's client secret replaced at Microsoft, as when it expires: once `onedrive-1`'s access token runs out, Microsoft refuses the old secret. The pool page says Microsoft refuses the app's secret, and the webhook's urgent alert says to enter a new one in Settings; the data set reads and files go to the others; a refresh doesn't end it. The new secret saved in Settings: the account is healthy at once, with no new sign-in, the files written meanwhile read, it takes new data, and the webhook gets "Fixed:" (ADR-0053) |
| `TestLossKilledMidUpload` | TritonDrive killed while WebDAV, S3 and NFS 4.2 write, with an NFS client holding a lock: every acknowledged file reads right after the restart, the SMB mount works again, and the NFS client has its lock back after the grace period |
| `TestLossBeyondTolerance` (runs last) | `s3-1` and `drive-2` lose the shards of 90 files written in one window: every protocol fails the same files with an error and reads the rest, none wrong; the pool page says "lost" and lists exactly the files that failed (ADR-0040). The alert "Some files can't be read" reaches the webhook, urgent, linking to the pool page, measured from the damage (ADR-0050) |

**Recovery** (`recovery_test.go`, topology `recovery.yaml`, as the losses
one).

| Scenario | What |
| --- | --- |
| `TestRecoveryOneDriveTokenRotatedThroughARestart` (runs first) | Files written until Microsoft has given `onedrive-1` a new refresh token, then every token issued before the scenario lapsed at once, as they do 90 days on, and TritonDrive killed and started again: it reaches the account with the newest token it kept (ADR-0053), never offers Microsoft a lapsed one, and the account is healthy, takes new data, and every file reads |
| `TestRecoveryPrivateVolumeAfterARestart` | A private volume (ADR-0045) with a share the bench user may write, from NFS clients too; ten files written through the web app, then TritonDrive killed and started again. Locked: the web app answers 403 `volume_locked`, NFS 4.2 and 3 are refused their mounts, and SMB's finds no share. The share user's WebDAV sign-in opens it and reads every file; SMB, NFS 4.2 and NFS 3 then read every file. Locked from the web app, NFS 4.2 is refused again; the administrator's password opens it, and NFS 4.2 reads every file |
| `TestRecoverySyncedSmallWritesSurviveAKill` | Small synced writes (ADR-0054) on a volume with faster saves (ADR-0067): four fio writers, each in its own 16 MiB of one 64 MiB file over NFS 3, write 4 KiB at random places, every write stable before the next, each with fio's check header. TritonDrive is killed straight after the last write, before its write log merges them, and started again. It must take bytes back from the log (`write_log_recovered_bytes` above 0) and drop no records; fio reads back and checks every write over NFS 3 at once, and over NFS 4.2 once the log has merged them all. The file must be 64 MiB over NFS 3 and through the web app once laid out and after the restart. Needs the write log: it fails with `E2E_WRITE_LOG=off`. |
| `TestRecoverySyncedWritesWaitForTheClouds` | The same with 128 KiB a writer on a volume as made, without faster saves: each synced write returns once it is in the accounts (ADR-0067). After the kill TritonDrive must take nothing back from the write log, and fio reads back and checks every write |
| `TestRecoveryDiskFlushedWritesSurviveAKill` | A disk (ADR-0056): 64 MiB written with `O_DIRECT` across the end of its first piece, and flushed. TritonDrive is killed at once and started again; the client connects again and reads back every byte |
| `TestRecoveryDiskOnALockedVolume` | A disk in a private volume, in use: 8 MiB written and flushed, then the volume locked. TritonDrive lets go of the disk, and refuses the client's connecting again while it is locked; once the volume is opened, the client connects and reads back every byte. The volume is deleted after |
| `TestRecoveryVolumeMadePrivateAfterARestart` | A normal volume with ten files made private (ADR-0052), its files read on; TritonDrive killed and started again. Locked: the web app answers 403 `volume_locked` and SMB finds no share. The share user's WebDAV sign-in opens it and reads every file; SMB then reads every file |
| `TestRecoveryServiceAccountAfterARestart` | A private volume whose share's NFS clients act as a service account and wait while it is locked (ADR-0046); ten files written through the web app, and NFS 4.2 and NFS 3 clients mount the share; then TritonDrive killed and started again. While the volume is locked both read through their mounts, and another NFS 4.2 client mounts the share and reads it: half a minute later all three are still waiting, and the volume still locked. A new NFS 3 mount is recorded (Linux does not wait at one). The service account's token opens the volume with nobody signing in, and all three go on to read every file right |
| `TestRecoveryTangAfterARestart` | A private volume a Tang server opens (ADR-0048): the bench's `tang`, added after comparing its thumbprint with `tang-show-keys` on it; ten files written through the web app, then TritonDrive killed and started again. The server's answer opens the volume with nobody signing in, measured from the restart, and NFS 4.2 reads every file. The Tang server stopped, and TritonDrive restarted: a minute and a half on the volume is still locked and Settings says the server does not answer; the server started again, the volume opens, measured, and NFS 4.2 reads every file. The server's keys rotated with `tangd-rotate-keys`: TritonDrive trusts the new signing key, measured; the old keys deleted and TritonDrive restarted, the volume opens again and NFS 4.2 reads every file |
| `TestRecoveryLevels` | The security level (ADR-0049). Ten files written to the bench's share, set up through the API and so at Automatic. *Your network* refused with no recovery key; one added, the level raised, the key file's slot gone and the master key replaced. TritonDrive killed and started again: it unlocks through the bench's `tang` with nobody signing in, measured from the restart, and NFS 4.2 reads every file. The Tang server stopped and TritonDrive restarted: 30 s on it is still locked and the API answers 503 `node_locked`; an NFS 4.2 read started then still waits 20 s on. The administrator's sign-in unlocks it, as the locked page does, and the read finishes with every file right, measured from the sign-in. Back at Automatic, a restart unlocks by itself and NFS 4.2 reads every file. Alerts (ADR-0050): none for the restart Tang unlocked; "TritonDrive is locked" for the one it couldn't, measured from the restart; "Fixed: TritonDrive is unlocked", measured from the sign-in |
| `TestRecoveryS3Lifecycle` | Lifecycle rules (ADR-0075) in a versioned bucket and one without, some due and some not, applied when TritonDrive starts: killed and started again, files past a rule's date go, by prefix and by tag, one written over WebDAV too, as does a delete marker alone; the versioned bucket keeps the files as earlier versions. A rule for a date to come, a disabled one, and ones for earlier versions and unfinished uploads after a day delete nothing. The activity log says what each run deleted, and a rule that moves files to other storage is refused |
| `TestRecoveryFromTheClouds` | The losses data set written and a metadata snapshot taken. A recovery key added (ADR-0044), then the master key rotated: every file version re-wrapped, the old master key retired, the pool's copy of the slots saved. The level raised to *Administrator* (ADR-0049). Five more files written. TritonDrive killed and its data directory emptied: set up again, its accounts added under the same names, the pool found and imported with the recovery key from before the rotation. The volume, both shares and the share user come back, every file the snapshots saw reads right, the five written after them are gone and their blocks deleted, SMB, NFS 4.2, S3 and WebDAV read with a new SMB password and S3 key, and the pool is healthy. The new machine, set up through the API, stays at *Automatic* and shows the old machine's *Administrator* until its administrator keeps its own |

**Kubernetes** (`k8s_test.go`, topology `smoke.yaml`): the CSI driver in a
kind cluster, its pods mounting the share of a private volume whose NFS
clients act as a service account and wait while it is locked (ADR-0046,
ADR-0047). Kubelet runs at its own pace, as it comes. Each cluster's driver
log, events and kubelet's volume lines go to `logs/k8s-<scenario>-*`.

| Scenario | What |
| --- | --- |
| `TestK8sPodThroughARestart` | Ten files written through the web app; a pod using a PersistentVolume of the driver's, the service account's token in its Secret, reads every one and writes a file the web app reads back. Kubelet's NodePublishVolume calls in the pod's first three minutes, each opening the volume with the Secret's token, and the time between them. TritonDrive killed and started again: the volume is locked and the pod's write waits. Kubelet's next call opens the volume with nobody signing in; measured, from the restart; the write goes on, the web app reads it right, the pod reads every file right, and it never restarted |
| `TestK8sTokenRefused` | Two pods, one whose volume's Secret holds a token TritonDrive never made, one a token since replaced (*Make a new token*): a minute on, both pending, their FailedMount events saying TritonDrive refused the token. The new token put in the second's Secret: it starts at kubelet's next try and reads every file; the first stays pending |

## Baselines

`baselines/speed.json` is a full speed run's figures on the machine that
recorded it, with its CPUs, memory, kernel and commit: each scenario's
measures, by name, with seconds, MiB/s, files a second and percentiles.
Every speed run writes the same form to its report as `baseline.json`; to
record a new baseline, copy a full run's (`E2E_SCALE` unset) over it.
Comparing runs with it comes next (PLAN.md, phase 5).

## Layout

```
test/e2e/
  PLAN.md, README.md
  go.mod             the bench's own module: it never imports TritonDrive's code
  compose.yaml       tritond, cloudsim, client, conformance, csi, tang
  run.sh             one run, start to report
  topologies/        cloud account topologies, one per suite
  cloudsim/          the simulator (package and Dockerfile)
  cmd/cloudsim/      its server and command
  client/            the client image
  tang/              the Tang server's image
  runner/            bootstrap, client drivers, measures, restarts, the alert
                     webhook, the report
  scenarios/         the scenarios
  baselines/         committed speed baselines
  reports/           run output (not committed)
```

## Developing it

cloudsim's own tests, and a build of everything, run without a bench:

```bash
docker compose -f build/docker/compose.test.yaml run --rm -w /src/test/e2e test \
  sh -c 'go vet ./... && go test -race ./cloudsim/'
```
