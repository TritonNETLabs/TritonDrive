<div align="center">

<img src="docs/assets/logo.svg" width="96" height="96" alt="TritonDrive logo">

# TritonDrive

**Turn the cloud storage you already have into one private, redundant NAS.**

Pool Google Drive, OneDrive, S3 buckets and your own disks. Encrypt
everything on your machine, protect it like RAID, and use it as network
drives over SMB, NFS, WebDAV, SFTP, S3 and NVMe/TCP.

[![Test and release](https://github.com/TritonNETLabs/TritonDrive/actions/workflows/ci.yml/badge.svg?branch=master)](https://github.com/TritonNETLabs/TritonDrive/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
![Platforms: amd64 and arm64](https://img.shields.io/badge/docker-amd64%20%7C%20arm64-2496ED?logo=docker&logoColor=white)

[Quick start](#quick-start) · [Features](#everything-it-does) · [Operations guide](docs/operations/README.md) · [Architecture](docs/architecture/README.md)

</div>

You probably have storage scattered everywhere: 15 GB free in every Google
account, a terabyte of OneDrive with Microsoft 365, a bucket on S3 or
Backblaze, an old USB disk. TritonDrive combines them into **one storage
pool**, encrypts everything **before it leaves your machine**, spreads it
with **mirroring or parity** so a lost account loses nothing, and serves it
back as **network drives** your computers already know how to use.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/how-it-works-dark.svg">
    <img src="docs/assets/how-it-works-light.svg" alt="Your devices connect to TritonDrive as network drives over SMB or WebDAV, mount it over NFS, use whole disks over NVMe/TCP, or use SFTP, S3 or the web app. TritonDrive keeps volumes and files, encrypts them, and spreads them across Google Drive and OneDrive accounts, S3-compatible buckets and local disks." width="100%">
  </picture>
</p>

## Why TritonDrive

**RAID across your cloud accounts.**
Mirror a volume across two accounts, or use parity across three, or double
parity across six. If an account is lost or locked, nothing is lost.
Regular checks find missing or damaged copies and repair them. Change a
volume's protection at any time; its files move in the background.

**Encrypted before anything leaves.**
Files are encrypted with AES-256-GCM on your machine, under keys only you
hold. Providers see random-looking blocks, nothing more. Private volumes
have keys of their own, so they stay closed until one of their members
signs in. You choose how TritonDrive unlocks after a restart: by itself,
only on your own network (with a Tang server), only when an
administrator signs in, or only with a recovery key.

**Every way to connect.**
SMB for Windows and Macs, with *Previous Versions*. NFS 4.2, 4.1 and 3.
WebDAV, SFTP, and an S3 API for backup tools and rclone. Whole disks over
NVMe/TCP for databases and virtual machines. A CSI driver for Kubernetes.
A file locked over one protocol is locked for all of them.

**Snapshots a stolen password can't delete.**
Every volume keeps hourly, daily and weekly snapshots from day one. Lock
them for a few days, and not even an administrator can delete them.
Restore a file, a folder or a whole volume from the web app, or from
*Previous Versions* in Windows.

**A file browser you'll actually use.**
Upload whole folders, and big files that carry on after a dropped
connection. Preview pictures, PDFs, video, sound and text, with
thumbnails and a grid view. Search by name, download folders as zips, and
get deleted files back from the trash for 30 days. Copies take no time and
no extra space. Share a file or a folder with anyone through a public
link, with a password and an expiry date if you like.

**Sign-in done properly.**
Codes from an authenticator app, app passwords for drive apps, and
lockouts for anyone guessing passwords. See where you're signed in, and
sign out anywhere. Sign in with authentik or any OpenID Connect provider.
An activity log shows who changed what, and alerts reach you by email, on
your phone (ntfy) or through a webhook.

**Never locked in.**
Lose the machine? Start TritonDrive anywhere, point it at your accounts
with your recovery key, and import the whole pool: volumes, files, shares
and users come back from the cloud.

**Small and fast.**
One container, under 20 MB to download with the web app included, for
x86-64 and ARM64, so it runs on a home server, a NAS box or a Raspberry
Pi. A local cache keeps recent files fast and fetches what you're about to
read. Small files are packed into larger objects, and daily limits keep
you inside each provider's quotas.

## See it

<p align="center">
  <img src="docs/assets/demo.gif" alt="A walk through the TritonDrive web app: signing in, the overview, cloud accounts and the kinds you can add, the storage pool and its redundancy profiles, creating a volume, browsing pictures as a grid and previewing one, a share's addresses for WebDAV, SMB, SFTP, NFS and S3, public links, the activity log, and dark mode." width="100%">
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
   browse their shares.

Behind the scenes, files are split into blocks, encrypted, and spread across
accounts. A copy of the pool's encrypted index is kept in the cloud too, so
the pool can always be rebuilt on new hardware.

## Quick start

You need [Docker](https://docs.docker.com/get-docker/).

**Run the published image** (x86-64 and ARM64; `latest` is the newest
release, also at `ghcr.io/tritonnetlabs/tritondrive`):

```bash
docker run -d --name tritondrive --restart unless-stopped \
  -p 8080:8080 -p 2222:2222 -p 9000:9000 \
  -e TD_PUBLIC_URL=http://localhost:8080 \
  -v tritondrive:/var/lib/tritondrive \
  tritonnetlabs/tritondrive:latest
```

**Or build and start it from this repository:**

```bash
git clone https://github.com/TritonNETLabs/TritonDrive.git
cd TritonDrive
docker compose -f deployments/compose.yaml up -d --build
```

Then open **http://localhost:8080**, create the administrator, and follow
*Getting started*: add accounts, create the pool, create a volume, share a
folder. Shares are on port 8080 (WebDAV), 2222 (SFTP) and 9000 (S3).

**For SMB shares**, use the image with Samba (tags ending in `-smb`) and
add `deployments/compose.smb.yaml`, which turns on NFS too:

```bash
docker compose -f deployments/compose.yaml -f deployments/compose.smb.yaml up -d --build
```

SMB needs a privileged container (`/dev/fuse` and `SYS_ADMIN`) and the host's
port 445. **For NFS alone**, the normal image is enough: set
`TD_NFS_LISTEN=:2049` and publish ports 2049 and 111 (TCP and UDP). Each
share lists the networks that may mount it. The
[operations guide](docs/operations/README.md#smb-and-nfs-shares) explains both,
and [disks over NVMe/TCP](docs/operations/README.md#disks-nvmetcp) too.

### Before you rely on it

- **Download the recovery key** from *Settings* and keep it somewhere safe.
  Without it nobody, including you, can restore the pool elsewhere.
- **Use HTTPS** beyond your own machine: put TritonDrive behind a reverse
  proxy with TLS, and set `TD_PUBLIC_URL` to its `https://` address.
  Windows only maps WebDAV drives with a password over HTTPS. Set
  `TD_TRUSTED_PROXIES` to the proxy, so TritonDrive sees people's real
  addresses.
- **Turn on a second sign-in step** for administrators in *Settings*.
- **Google Drive and OneDrive** accounts need a free Google OAuth client
  or Microsoft app. The web app's *Settings* page walks you through each.
- **Keep an independent backup** of anything you can't afford to lose.
  Snapshots live in the same pool, so they aren't one.

Everything else is in the [operations guide](docs/operations/README.md):
all options, single sign-on, alerts, Prometheus, snapshots, public links,
Kubernetes, and moving to new hardware.

## Everything it does

| | |
| --- | --- |
| **Storage** | Google Drive, OneDrive (personal accounts), any S3-compatible service (AWS, Cloudflare R2, Backblaze B2, Wasabi, MinIO), local and USB disks. [Which services, and what each gives free](docs/operations/providers.md). Each account's size, daily upload and download limits, a speed test and traffic history. Rebalance the pool, or drain an account to retire it. |
| **Protection** | Single copy, mirror, triple mirror, parity or double parity, per volume, changeable later. Regular checks and automatic repair. Lost blocks are recorded and shown. |
| **Encryption and keys** | AES-256-GCM with a key per file. Recovery keys and passphrases, key rotation, private volumes, service accounts for apps, Tang servers, and four security levels for restarts. |
| **Shares** | SMB, NFS (4.2, 4.1 and 3), WebDAV, SFTP, S3, disks over NVMe/TCP, and a Kubernetes CSI driver. Read-only or read-write for each user and group. Owners, groups and Windows-style permissions, set from Windows' *Security* tab or the web app. Symbolic and hard links, file attributes, and Mac metadata without `._` files. Locks that hold across protocols. S3 tools can make their own buckets, with tags, CORS rules, versioning, Object Lock, lifecycle rules and bucket policies, and a bucket can be public. |
| **Snapshots** | Hourly, daily and weekly, lockable. Restore a file, a folder or a volume. A hidden `.tritondrive-snapshots` folder in every share, and *Previous Versions* in Windows. |
| **Web app** | Accounts, pool, volumes, shares, users and settings in one place, on desktop and phone, in light or dark. A file browser with trash, search, previews, thumbnails, folder and resumable uploads, zip downloads, moves, instant copies and public links. |
| **Sign-in and audit** | Users with their own web sign-in, single sign-on (OpenID Connect), authenticator codes, app passwords, lockouts for password guessing, a list of sign-ins to end, and an activity log you can download. |
| **Monitoring** | Alerts by email, ntfy and webhook. Prometheus metrics at `/metrics`. |

## Status

TritonDrive works end to end today. Its features are covered by automated
tests, including a bench that runs real clients against simulated clouds.
It's young software: keep an independent backup of anything you can't
afford to lose.

Not there yet: cloud key management (KMS), Time Machine backups for Macs,
SSH keys for SFTP, OneDrive work and school accounts, and running more than
one node. See the [roadmap notes](AGENTS.md#status).

## For developers

Everything builds and tests in Docker; no local Go or Node is needed.

```bash
docker compose -f build/docker/compose.test.yaml run --rm test   # Go: format, vet, race-enabled tests
docker compose -f build/docker/compose.test.yaml run --rm shares # FUSE and SMB tests (needs /dev/fuse)
docker compose -f build/docker/compose.test.yaml run --rm web    # web app: type-check, tests, build
docker compose -f build/docker/compose.test.yaml run --rm disks  # disks over NVMe/TCP (needs nvme-tcp on the host)
make e2e-smoke                                                   # the end-to-end bench: real clients, simulated clouds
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
build/       Container and packaging inputs; demo/ records the GIF above
configs/     Example configuration
deployments/ Compose files for running a node (compose.smb.yaml adds SMB and NFS),
             and kubernetes/ for the CSI driver
docs/        Architecture, decision records, operations, session history
src/         Go module sources
  cmd/         tritond (daemon), tritondrive-csi (Kubernetes CSI driver),
               tritonctl (admin CLI, not written yet)
  internal/
    blockstore/  L1  backends (memory, folder, s3, gdrive, onedrive),
                     redundancy, cache, pool format, stack lifecycle
    crypto/      L2  framed AEAD, per-file keys, sealed blobs; keys/ for KEKs
    vfs/         L3a volumes, files, copy-on-write; meta/ is the namespace DB
    adapter/     L3b webdav/, sftp/, nfs/, smb/ (Samba over fuse/), s3/,
                     nvme/ shares and disks; httpapi/ for the web app
    server/      L4  control plane
    webui/       L4  the embedded web app
    auth/            single sign-on, sign-in protection, authenticator codes
    alert/           alerts by email, ntfy and webhook
    observability/   Prometheus metrics and speed figures
    dbdriver/        database drivers by name; sqlitedb/ opens the SQLite ones
    keylock/         a lock per key
    config/          not used yet: the daemon reads TD_* variables
    e2e/             tests spanning layers
test/        Test map, integration tests, and the end-to-end bench (e2e/)
web/         The React + TypeScript web app
```

</details>

## License

MIT. See [LICENSE](LICENSE).
