# 2026-12-15: which storage services TritonDrive can use

## Asked

Is there a list of cloud providers, their free storage, their limits and
whether TritonDrive supports them? There wasn't: the README and a few ADRs
named providers in passing. So the providers were researched and the list
written.

## Done

[docs/operations/providers.md](../operations/providers.md): about 60
services in five groups (big personal clouds, smaller personal clouds, big
object storage, other S3 services, storage boxes), and S3 servers you run
yourself. Each has its free storage, cheapest paid plan, the limits that
matter for TritonDrive's objects (a few MiB, 16 MiB at most), its account
rules, and its sources. Checked against each provider's own pages; figures
from others are marked unconfirmed. Linked from the README, the operations
guide and AGENTS.md.

## Found

- **Deleted blocks can keep costing.** Google Cloud Storage keeps deleted
  objects 7 days and bills them. Wasabi bills every object for 90 days,
  Storj for 30. Backblaze B2 keeps older versions for good unless the
  bucket's lifecycle says otherwise; a delete by name removes the newest.
  TritonDrive's S3 driver deletes by name and rewrites only the pool's
  record and key slots, so this costs little, but whether B2 removes or
  hides on an S3 delete isn't stated. The operations guide now points to
  the setup steps.
- **Free storage for good, with a driver today:** Oracle Cloud 20 GB,
  Google Drive 15 GB, Cloudflare R2 10 GB, Backblaze B2 10 GB, OneDrive
  5 GB, Filebase 5 GB, Google Cloud Storage 5 GB: about 70 GB in all.
- **One free account per person:** Dropbox, Proton Drive, pCloud,
  Icedrive, Koofr and Oracle Cloud forbid more.
- **Accounts nobody signs in to:** Microsoft's agreement from 2026-09-30
  says sign in to OneDrive at least once a year. Whether an app's use
  counts isn't stated.
- **Google** holds every project to its new free Standard tier limits
  from 2027-04-01.
- **Gone or changed:** Tebi closed (March 2026), Synology C2 merged into
  C2 OneStorage, MinIO's community edition archived, Icedrive closed
  WebDAV to new users, Yandex made WebDAV paid only.
- **Drivers that would open the most:** WebDAV (Koofr, MagentaCLOUD,
  Nextcloud hosts, HiDrive, Hetzner Storage Box) and SFTP (rsync.net,
  HiDrive, Hetzner Storage Box), before Dropbox and Box.

## Not checked

No service was tried with TritonDrive. MEGA's and Scaleway's sites refused
automated reads, so their figures are second-hand. The *Least sure of*
section of the document lists the rest.
