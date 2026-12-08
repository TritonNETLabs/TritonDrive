<div align="center">

# TritonDrive

**Turn the cloud storage you already have into one private, redundant NAS.**

[![ci](https://github.com/TritonNET/TritonDrive/actions/workflows/ci.yml/badge.svg?branch=master)](https://github.com/TritonNET/TritonDrive/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
![Platforms: amd64 and arm64](https://img.shields.io/badge/docker-amd64%20%7C%20arm64-2496ED?logo=docker&logoColor=white)

</div>

You probably have storage scattered everywhere: 15 GB free in every Google
account, a terabyte of OneDrive with Microsoft 365, a bucket on S3 or
Backblaze, an old USB disk. TritonDrive combines
them into **one storage pool**, encrypts everything **before it leaves your
machine**, spreads it with **mirroring or parity** so a lost account loses
nothing, and serves it back as **network drives** your computers already know
how to use.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/how-it-works-dark.svg">
    <img src="docs/assets/how-it-works-light.svg" alt="Your devices connect to TritonDrive as network drives over SMB or WebDAV, mount it over NFS, or use SFTP or the web app. TritonDrive keeps volumes and files, encrypts them, and spreads them across Google Drive accounts, S3-compatible buckets and local disks." width="100%">
  </picture>
</p>

## Why TritonDrive

- **Private by design.** Files are encrypted with AES-256-GCM on your own
  machine, under a key only you hold. A provider, or anyone who breaks into
  one of your accounts, sees nothing but random-looking blocks. TritonDrive
  keeps to its own folder in Google Drive and OneDrive and can't see your
  other files.
- **No single point of failure.** Pick the protection per volume: a mirror
  across two accounts (like RAID 1), parity across three (like RAID 5), or
  double parity across six (like RAID 6). Change it later, and its files
  move in the background. Missing or damaged copies are found
  by regular checks and repaired automatically. When something needs you,
  TritonDrive tells you by email, on your phone, or through a webhook.
- **It's a real NAS.** Volumes, folders, users, and read-only or read-write
  shares. Map a share as a network drive on Windows, macOS or Linux over SMB
  or WebDAV, mount it over NFS (4.2, 4.1 or 3) from the machines on your
  network, use any SFTP client, or point backup tools and rclone at it as
  S3. Give a Linux server a disk of its own over NVMe/TCP, for a database
  or virtual machines. Symbolic and hard links and file attributes are kept, so Macs leave no
  `._` files behind, and files have owners and Windows-style permissions,
  set from Windows' Security tab or the web app. A file locked over one protocol is locked
  for all of them, so nobody overwrites what someone else has open. Manage everything from a clean web app, and sign in
  with authentik or any OpenID Connect provider if you run one.
- **Use storage you already pay for, or get free.** Mix Google Drive,
  OneDrive, any S3-compatible service (AWS, Cloudflare R2, Backblaze B2,
  Wasabi, MinIO) and local or USB disks. Add accounts as you grow; drain one
  to retire it.
- **Never locked in.** Lose the machine? Start TritonDrive anywhere, point it
  at your accounts with your recovery key, and import the whole pool:
  volumes, files, shares and users come back from the cloud.
- **One small container.** About 40 MB, web app included, for x86-64 and
  ARM64, so it runs on a home server, a NAS box or a Raspberry Pi. SMB comes
  in a second image with Samba, for those who want it.

## See it

<p align="center">
  <img src="docs/assets/demo.gif" alt="A walk through the TritonDrive web app: the overview, cloud accounts, adding an account, the storage pool and its redundancy profiles, creating a volume, browsing files, connecting to a share, and dark mode." width="100%">
</p>

## How it works

1. **Add your accounts.** Sign in to Google Drive or OneDrive, enter an S3
   bucket's keys, or point at a folder. TritonDrive tests each one and shows
   its total and free space.
2. **Create a pool, then volumes.** The pool combines your accounts. Each
   volume chooses how much protection it needs:

   | Protection | Accounts needed | Survives losing | Space used per GB |
   | --- | --- | --- | --- |
   | Single copy | 1 | nothing | 1 GB |
   | Mirror | 2 | 1 account | 2 GB |
   | Triple mirror | 3 | 2 accounts | 3 GB |
   | Parity | 3 | 1 account | 1.5 GB |
   | Double parity | 6 | 2 accounts | 1.5 GB |

3. **Share folders.** Create users, give them read-write or read-only access
   to a folder, and connect. The web app shows the exact address and steps
   for each operating system. Each user can also sign in to the web app to
   browse their shares and change their password.

Behind the scenes, files are split into blocks, encrypted, and spread across
accounts. A local cache keeps recent data fast and fetches what you are
about to read before you reach it, and a copy of the pool's encrypted index
is kept in the cloud, so the pool can always be rebuilt on new hardware.

## Run it

You need [Docker](https://docs.docker.com/get-docker/).

**Build and start it from this repository:**

```bash
git clone https://github.com/TritonNET/TritonDrive.git
cd TritonDrive
docker compose -f deployments/compose.yaml up -d --build
```

**Or run the published image** (x86-64 and ARM64; `latest` is the newest
release, `edge` follows `master`):

```bash
docker run -d --name tritondrive --restart unless-stopped \
  -p 8080:8080 -p 2222:2222 \
  -e TD_PUBLIC_URL=http://localhost:8080 \
  -v tritondrive:/var/lib/tritondrive \
  tritonnet/tritondrive:latest
```

Then open **http://localhost:8080**, create the administrator, and follow
*Getting started*: add accounts, create the pool, create a volume, share a
folder. Shares are on port 8080 (WebDAV), 2222 (SFTP) and 9000 (S3).

**For SMB and NFS shares**, use the image with Samba (tags ending in `-smb`)
and add `deployments/compose.smb.yaml`:

```bash
docker compose -f deployments/compose.yaml -f deployments/compose.smb.yaml up -d --build
```

SMB needs a privileged container (`/dev/fuse` and `SYS_ADMIN`) and the host's
port 445; NFS (port 2049 for NFSv4, with a port mapper on 111 for NFSv3
clients' locks) has no passwords, so each share lists the networks that
may mount it. The [operations guide](docs/operations/README.md#smb-and-nfs-shares)
explains both.

Before you rely on it:

- **Download the recovery key** from *Settings* and keep it somewhere safe.
  Everything is encrypted with it; without it nobody, including you, can
  restore the pool elsewhere.
- **Use HTTPS** for access beyond your own machine: put TritonDrive behind a
  reverse proxy with TLS and set `TD_PUBLIC_URL` to its `https://` address.
  Windows only maps WebDAV drives with a password over HTTPS.
- **Wrong passwords:** someone guessing passwords is refused for a while,
  and *Settings* shows who. Behind a reverse proxy, set
  `TD_TRUSTED_PROXIES` to it, so TritonDrive sees people's addresses
  ([operations guide](docs/operations/README.md#wrong-passwords)).
- **A second sign-in step:** anyone can add an authenticator app in
  *Settings*, so signing in asks for a code after the password. WebDAV
  and SFTP apps then use app passwords. Administrators can require it
  ([operations guide](docs/operations/README.md#a-second-sign-in-step)).
- **Activity log:** administrators see who changed what, and when, on
  *Activity log*, and can download it. Everyone sees their own
  account's recent activity in *Settings*
  ([operations guide](docs/operations/README.md#activity-log)).
- **Google Drive** and **OneDrive** accounts need a free Google OAuth client
  or Microsoft app; the web app's *Settings* page walks you through each.
- **Single sign-on (optional):** to sign in with authentik or another OpenID
  Connect provider, set the `TD_OIDC_*` options. Members of the group you
  name are administrators, so there is no administrator to create.
- **Speed and monitoring:** each account's speed shows in the web app, with
  a speed test button. Set `TD_METRICS_TOKEN` to let Prometheus scrape
  `/metrics`.
- **Snapshots:** every volume keeps hourly, daily and weekly snapshots from
  the start; restore a file, a folder or the whole volume from the file
  browser, or from *Previous Versions* on Windows. Over any protocol,
  each share's hidden `.tritondrive-snapshots` folder holds them, to copy
  files back from. Consider *locking* them
  for a few days, so even a stolen administrator sign-in can't delete them
  ([operations guide](docs/operations/README.md#volume-snapshots)).
- **The file browser** keeps what you delete in a trash for 30 days, asks
  before replacing a file, goes on with big uploads after a dropped
  connection, and downloads folders as zips. It searches by name and
  shows pictures, PDFs, sound, video and text, with thumbnails. Copies
  in a volume take no time and no space
  ([operations guide](docs/operations/README.md#the-file-browser)).
- **Public links** share a file or a folder with people who have no
  account, read-only, with a password and an expiry if you like. They
  are off until you turn them on
  ([operations guide](docs/operations/README.md#public-links)).

All options, HTTPS, Google and Microsoft sign-in, authentik, Prometheus, and moving to new
hardware are covered in the [operations guide](docs/operations/README.md).

## Status

TritonDrive works end to end today: accounts, pool, volumes, encryption,
redundancy and repair, volume snapshots (scheduled, lockable, restorable,
and earlier versions over every protocol, Previous Versions on Windows), small files packed together so a folder
of them uploads and downloads in a few large objects, large files fetched
ahead while they are read, SMB, NFS (4.2, 4.1 and 3), WebDAV, SFTP and S3 shares, disks over NVMe/TCP, symbolic
and hard links and file attributes (Windows' hidden flags and streams, Mac
metadata without `._` files), owners, groups and permissions (ACLs), locks
that hold across protocols, the web app, and importing a pool on new hardware, all
covered by automated tests. It's young software: keep an independent backup of anything you
can't afford to lose; snapshots live in the same pool, so they aren't one.

Not there yet: cloud key management (KMS). See the [roadmap notes](AGENTS.md#status).

## For developers

Everything builds and tests in Docker; no local Go or Node is needed.

```bash
docker compose -f build/docker/compose.test.yaml run --rm test   # Go: format, vet, race-enabled tests
docker compose -f build/docker/compose.test.yaml run --rm shares # FUSE and SMB tests (needs /dev/fuse)
docker compose -f build/docker/compose.test.yaml run --rm web    # web app: type-check, tests, build
```

The code is a stack of four layers, each with a specification and a
scenario-to-test matrix:

| Layer | What it does | Spec |
| --- | --- | --- |
| 1. Pool | Provider drivers, placement, mirroring and parity, repair, cache | [layer1.md](docs/architecture/layer1.md) |
| 2. Encryption | Per-file keys, authenticated encrypted frames, sealed secrets | [layer2.md](docs/architecture/layer2.md) |
| 3. Files and shares | Volumes, directories, quotas, copy-on-write, SMB, NFS, WebDAV, SFTP, S3, disks over NVMe/TCP | [layer3.md](docs/architecture/layer3.md) |
| 4. Server and web app | Users, accounts, pool lifecycle, JSON API, React app | [layer4.md](docs/architecture/layer4.md) |

Start with [AGENTS.md](AGENTS.md), the project guide for people and AI tools;
then the [architecture overview](docs/architecture/README.md), the
[decision records](docs/architecture/adr/), the [test map](test/README.md),
and [releasing](docs/operations/releasing.md).

<details>
<summary>Repository layout</summary>

```
build/       Container and packaging inputs
configs/     Example configuration
deployments/ Compose files for running a node (compose.smb.yaml adds SMB and NFS)
docs/        Architecture, decision records, operations, session history
src/         Go module sources
  cmd/         tritond (daemon), tritonctl (admin CLI, not written yet)
  internal/
    blockstore/  L1  backends (memory, folder, s3, gdrive, onedrive),
                     redundancy, cache, pool format, stack lifecycle
    crypto/      L2  framed AEAD, per-file keys, sealed blobs; keys/ for KEKs
    vfs/         L3a volumes, files, copy-on-write; meta/ is the namespace DB
    adapter/     L3b webdav/, sftp/, nfs/, smb/ (Samba over fuse/) shares;
                     httpapi/ for the web app
    server/      L4  control plane
    webui/       L4  the embedded web app
    e2e/             tests spanning layers
test/        Test map, integration tests, and the end-to-end bench (e2e/)
web/         The React + TypeScript web app
```

</details>

## License

MIT. See [LICENSE](LICENSE).
