# TritonDrive

**Turn the cloud storage you already have into one private, redundant NAS.**

[![Latest release](https://img.shields.io/github/v/release/TritonNETLabs/TritonDrive?label=release)](https://github.com/TritonNETLabs/TritonDrive/releases/latest)
[![Tests](https://github.com/TritonNETLabs/TritonDrive/actions/workflows/ci.yml/badge.svg?branch=master)](https://github.com/TritonNETLabs/TritonDrive/actions/workflows/ci.yml)
[![Image size](https://img.shields.io/docker/image-size/tritonnetlabs/tritondrive/latest)](https://hub.docker.com/r/tritonnetlabs/tritondrive/tags)
[![Pulls](https://img.shields.io/docker/pulls/tritonnetlabs/tritondrive)](https://hub.docker.com/r/tritonnetlabs/tritondrive)

TritonDrive pools Google Drive and OneDrive accounts, S3 buckets and your
own disks. It encrypts everything on your machine, spreads it so that
losing an account loses nothing, and serves it back as network drives.

**Newest release: [{{VERSION}}](https://github.com/TritonNETLabs/TritonDrive/releases/tag/v{{VERSION}}), {{DATE}}.**

## What it does

- **RAID across your cloud accounts.** Mirror, parity or double parity.
  Regular checks find damaged copies and repair them.
- **Encrypted before anything leaves.** Keys only you hold. Providers see
  random-looking blocks, nothing more.
- **Every way to connect.** SMB, NFS, WebDAV, SFTP, S3 and NVMe/TCP, and a
  web app with a file browser.
- **Snapshots a stolen password can't delete.** Hourly, daily and weekly.
  Lock them for a few days, and not even an administrator can delete them.
- **Never locked in.** Lose the machine, and your recovery key brings the
  whole pool back anywhere.
- **Small.** One container, under 20 MB to download, for a home server, a
  NAS or a Raspberry Pi.

## Run it

```bash
docker run -d --name tritondrive --restart unless-stopped \
  -p 8080:8080 -p 2222:2222 -p 9000:9000 \
  -e TD_PUBLIC_URL=http://localhost:8080 \
  -v tritondrive:/var/lib/tritondrive \
  tritonnetlabs/tritondrive:latest
```

Then open http://localhost:8080 and create the administrator. The web app
walks you through the rest. Before you rely on it, read
[these five points](https://github.com/TritonNETLabs/TritonDrive#before-you-rely-on-it),
starting with keeping your recovery key safe.

## Which tag

| Tag | What you get |
| --- | --- |
| `latest` | The newest release |
| `{{VERSION}}` | This release, so you choose when to upgrade |
| `{{MINOR}}` | The newest {{MINOR}} release |
| `latest-smb`, `{{VERSION}}-smb` | The same with Samba, for SMB shares ([how to run it](https://github.com/TritonNETLabs/TritonDrive/blob/master/docs/operations/README.md#smb-and-nfs-shares)) |

Every tag works on x86-64 and ARM64. The same images are on GitHub's
registry as `ghcr.io/tritonnetlabs/tritondrive`.

## Learn more

- [Everything it does, with pictures](https://github.com/TritonNETLabs/TritonDrive#readme)
- [The operations guide](https://github.com/TritonNETLabs/TritonDrive/blob/master/docs/operations/README.md):
  every option, HTTPS, SMB and NFS, sign-in, alerts and moving to new
  hardware
- [Release notes](https://github.com/TritonNETLabs/TritonDrive/releases)
- [Report a problem](https://github.com/TritonNETLabs/TritonDrive/issues)

TritonDrive is open source, under the MIT License.
