# Storage providers

Which cloud storage services TritonDrive can use, how much each gives free,
and the limits that matter for it.

Checked on 2026-12-15 against each provider's own pages. Prices and limits
change often: check the provider's page before you rely on a number.

- **Not published**: the provider's pages don't say.
- **Unconfirmed**: the figure comes only from others, such as rclone's
  documentation, reviews or forums, or from a page we couldn't read in
  full.

## What TritonDrive can use today

TritonDrive has four kinds of account (*Storage → Accounts → Add*):

- **Google Drive**: its own driver. Tested against a stand-in that behaves
  like Drive.
- **OneDrive**, personal accounts: its own driver (ADR-0053). Tested
  against a stand-in. Four details still need checking against a real
  account.
- **S3-compatible storage**: one driver for any service that speaks S3.
  Tested against a stand-in S3 server. None of the S3 services below has
  been tried with TritonDrive itself.
- **Local or mounted folder**: anything this machine can mount, such as a
  second disk or a network share.

The *TritonDrive* column in the tables below says how each service fits:

| Mark | Meaning |
|---|---|
| **Yes** | Its own driver. |
| **S3** | Works through *S3-compatible storage*; not tried with that service. |
| **Mount** | Mount it on this machine and add it as a folder; not tried. |
| **Could add** | It has an API a driver could use; no driver yet. |
| **No** | No API for other apps, its terms forbid this use, or it's gone. |

## What matters for TritonDrive

- **Object size.** TritonDrive stores objects of a few MiB, 16 MiB at
  most: whole blocks, parity pieces of a block, and small files packed
  about 4 MiB together. Limits on file size, and minimum billed sizes of
  128 KiB or less, don't matter.
- **Requests.** Every block is one request to each account that holds a
  piece of it. A limit on requests a second matters more than one on bytes.
  TritonDrive slows down for an account that refuses (ADR-0070).
- **Deletes.** TritonDrive replaces blocks when files change and deletes
  the old ones. A service that keeps deleted objects, or bills each object
  for a minimum time, charges for them. See [Setting up an S3
  service](#setting-up-an-s3-service).
- **Accounts nobody signs in to.** Some services close accounts that no
  person signs in to for a while. Whether an app's use counts is rarely
  stated.
- **One account per person.** Several services forbid more than one free
  account per person: Dropbox, Proton Drive, pCloud, Icedrive, Koofr and
  Oracle Cloud. Use one free account at each of several services instead.
  It's also safer: accounts at one company can fail together.

## Free storage you can use today

Free for good, one account each, with no trial ending:

| Service | Free | TritonDrive |
|---|---|---|
| Oracle Cloud Object Storage | 20 GB | S3 |
| Google Drive | 15 GB, shared with Gmail and Photos | Yes |
| Cloudflare R2 | 10 GB | S3 |
| Backblaze B2 | 10 GB | S3 |
| OneDrive | 5 GB, shared with Outlook.com | Yes |
| Filebase | 5 GB | S3 |
| Google Cloud Storage | 5 GB, in three US regions; needs a paid billing account | S3 |

That's about 70 GB in all. With Parity, which stores three pieces for every
two pieces of data, that pool holds about two thirds of it. Each one's
terms are in the sections below.

## All providers at a glance

| Service | Kind | Free | TritonDrive |
|---|---|---|---|
| Google Drive | Personal cloud | 15 GB | Yes |
| OneDrive (personal) | Personal cloud | 5 GB | Yes |
| Oracle Cloud | Object storage | 20 GB | S3 |
| Cloudflare R2 | Object storage | 10 GB | S3 |
| Backblaze B2 | Object storage | 10 GB | S3 |
| Filebase | Object storage | 5 GB | S3 |
| Google Cloud Storage | Object storage | 5 GB | S3 |
| IBM Cloud | Object storage | 5 GB for 12 months | S3 |
| IDrive e2 | Object storage | 10 GB (terms not given) | S3 |
| Amazon S3 | Object storage | Credits only | S3 |
| Wasabi | Object storage | Trial | S3 |
| Storj | Object storage | Trial | S3 |
| Scaleway | Object storage | Trial | S3 |
| Impossible Cloud | Object storage | Trial | S3 |
| Synology C2 | Object storage | Trial | S3 |
| OVHcloud | Object storage | Credit | S3 |
| DigitalOcean, Akamai, Hetzner, Contabo, Exoscale, Vultr | Object storage | None | S3 |
| MEGA S4 | Object storage | None (in MEGA Pro plans) | S3 |
| Hetzner Storage Box | Storage box | None | Mount |
| Dropbox | Personal cloud | 2 GB | Could add |
| Box | Personal cloud | 10 GB | Could add |
| pCloud | Personal cloud | 2–10 GB | Could add |
| Koofr | Personal cloud | 10 GB | Could add |
| Yandex Disk | Personal cloud | 5 GB | Could add |
| Filen | Personal cloud | 10 GB | Could add |
| MagentaCLOUD, Nextcloud hosts | Personal cloud | 1–8 GB | Could add |
| rsync.net | Storage box | None | Could add |
| STRATO HiDrive | Personal cloud | None (trial) | Could add |
| Azure Blob Storage | Object storage | Credit, then about 5 GB for 12 months (unconfirmed) | Could add |
| Proton Drive, MEGA, iCloud Drive, Amazon Photos | Personal cloud | 2–20 GB | No |
| Icedrive, Sync.com, Jottacloud, Internxt, TeraBox, Degoo, Tresorit, MediaFire, OpenDrive, Zoho WorkDrive, Mail.ru, Infomaniak kDrive | Personal cloud | 1 GB–1 TB | No |
| BorgBase, Synology C2 Storage | Backup only | — | No |
| Amazon Drive, Tebi | Gone | — | No |

## Big personal clouds

| Service | API | Free | Cheapest paid | Limits that matter | Account rules |
|---|---|---|---|---|---|
| Google Drive | REST (Drive API) | **15 GB**, for good, shared with Gmail and Photos | Google One 100 GB (NZ$3.49/month; Google showed New Zealand prices) | 750 GB uploaded a day. 1,000,000 quota units a minute per project and 325,000 per user; an upload costs 50. About 2 new files a second in practice (rclone, unconfirmed) | Unused for 2 years: may be deleted. Over its space for 2 years: files may be deleted |
| OneDrive (personal) | REST (Microsoft Graph) | **5 GB**, shared with Outlook.com attachments | Microsoft 365 Basic, 100 GB (US$1.99/month when it launched; unconfirmed now) | Not published for personal accounts; refusals come with a time to wait | **Sign in at least once a year**, or Microsoft may close the OneDrive (its agreement from 2026-09-30). Over its space for 6 months: may be deleted |
| Dropbox (Basic) | REST | **2 GB** | Plus, 2 TB ($11.99/month, or $9.99 a month yearly; currency not shown) | Not published; refusals come with a time to wait; writes at once are refused with `too_many_write_operations` | No sign-in or file changes for 12 months: closed. **Its terms forbid getting around storage limits and making accounts in bulk** |
| Box (Individual) | REST | **10 GB** | Personal Pro, 100 GB (price not shown) | **250 MB largest file** on free accounts. 1,000 requests and 240 uploads a minute per user | One account per person; automated use outside the API forbidden |
| Proton Drive | None for other apps yet | 2 GB; 5 GB after its checklist | Drive Plus, 200 GB (US$4.99/month) | Heavy traffic throttled; numbers not published | **Its terms forbid more than one free account per person.** Unused for 24 months: may be deleted |
| MEGA | Undocumented (its SDK only) | 20 GB (MEGA's App Store listing) | Pro Lite (about €4.99/month, unconfirmed) | Free downloads about 1 GB a day (unconfirmed). Many sign-ins can block an account for about a week (rclone) | Unused free accounts may be removed after about 3 months (unconfirmed) |
| MEGA S4 | S3 | None: part of the Pro plans | In the Pro plans | Downloads up to 5× what you store (from a partner's page) | — |
| iCloud Drive | None | 5 GB | iCloud+ 50 GB (US$0.99/month) | — | Its terms forbid automated access |
| Amazon Photos | None | 5 GB; unlimited photos with Prime | 100 GB (US$1.99/month) | — | Personal, non-commercial use |
| Amazon Drive | — | — | — | — | **Closed on 2023-12-31** |

What this means for TritonDrive:

- **Google Drive.** TritonDrive asks only for its own hidden app folder
  (the `drive.appdata` permission). Google doesn't class it as sensitive,
  so your own Google app needs no review by Google. Publish the app, or
  Google ends each sign-in after 7 days (see the [operations
  guide](README.md)).
- From **2027-04-01** Google holds every project to the limits of its new
  free *Standard tier*, unless the project pays for more. Whether those
  limits match today's isn't published. Watch for refusals after that
  date.
- **OneDrive.** A person may never sign in to an account only TritonDrive
  uses. Microsoft doesn't say whether an app's use counts as signing in.
  Sign in on the web once a year to be safe.
- **Dropbox** and **Box** have APIs a driver could use. Box's 250 MB file
  limit doesn't matter. Dropbox's terms forbid several free accounts used
  to get around its limits: use one account, or a paid one.
- **Proton Drive, MEGA, iCloud Drive** and **Amazon Photos** can't be
  supported properly. They have no API meant for other apps, or their
  terms forbid automated use. MEGA S4 is S3, so it works today.

Sources:

- Google Drive: https://support.google.com/googleone/answer/9004014,
  https://one.google.com/about/plans,
  https://developers.google.com/workspace/drive/api/guides/limits,
  https://developers.google.com/workspace/drive/api/guides/api-specific-auth,
  https://developers.google.com/workspace/guides/quota-usage-tiers,
  https://support.google.com/accounts/answer/12418290,
  https://support.google.com/googleone/answer/9312312,
  https://rclone.org/drive/
- OneDrive: https://support.microsoft.com/en-us/onedrive/microsoft-storage-faqs,
  https://www.microsoft.com/en-us/servicesagreement,
  https://learn.microsoft.com/en-us/graph/throttling-limits,
  https://learn.microsoft.com/en-us/graph/api/driveitem-createuploadsession?view=graph-rest-1.0
- Dropbox: https://www.dropbox.com/plans,
  https://docs.dropboxapi.com/dropbox-api/docs/performance,
  https://help.dropbox.com/accounts-billing/settings-sign-in/email-about-inactive-account,
  https://www.dropbox.com/acceptable_use
- Box: https://www.box.com/pricing/individual,
  https://developer.box.com/guides/api-calls/permissions-and-errors/rate-limits/,
  https://support.box.com/hc/en-us/articles/360043697314-Understand-the-Maximum-File-Size-You-Can-Upload-to-Box,
  https://www.box.com/legal/termsofservice
- Proton Drive: https://proton.me/drive/pricing,
  https://github.com/ProtonDriveApps/sdk, https://proton.me/legal/terms
- MEGA (its own sites refused automated reads):
  https://apps.apple.com/us/app/mega/id706857885, https://rclone.org/mega/,
  https://rclone.org/s3/, https://www.acronis.com/en/integrations/mega-s4
- Apple: https://support.apple.com/en-us/108047,
  https://www.apple.com/legal/internet-services/icloud/
- Amazon: https://rclone.org/amazonclouddrive/,
  https://www.aboutamazon.com/news/amazon-prime/how-to-use-amazon-photos-storage

## Smaller personal clouds

| Service | API | Free | Cheapest paid | Limits and rules | TritonDrive |
|---|---|---|---|---|---|
| pCloud | REST | 2 GB; up to 10 GB through its tutorial and invites | Premium 500 GB (about $4.99/month, unconfirmed) | Unused for 12 months: deleted. **Its terms forbid more than one account** | Could add |
| Koofr | REST, WebDAV (app password) | **10 GB, for good, no card** | €0.50/month for 10 GB more, paid yearly | Unused for 2 years: deleted. **Its terms forbid several free accounts** | Could add |
| Yandex Disk | REST | 5 GB | 1 TB, $28.99 a year | 40 requests a second; 1 GB largest file. Apps must show Yandex's logo. WebDAV paid only since 2026-06-22. Unused for 2 years: blocked, then deleted | Could add |
| Filen | REST, documented | 10 GB (not for accounts made through a VPN) | Pro I, 200 GiB, €1.99/month | Uploads go in 1 MiB pieces: 16 requests for each 16 MiB object. Sign in every 3 months. Its terms forbid automated use despite the public API | Could add, after asking Filen |
| MagentaCLOUD (Telekom) | WebDAV | 1 GB; 5 GB for some Telekom customers | 100 GB, €1.95/month | 100 GB moved a month on the free plans | Could add |
| Nextcloud hosts | WebDAV | 2–8 GB | Varies | Set by each host | Could add |
| STRATO HiDrive | REST; WebDAV, SFTP with some plans | None since 2020; trial only | 500 GB, €3.50/month | Each app needs its own key from STRATO | Could add |
| Infomaniak kDrive | REST | 15 GB (my kSuite) | my kSuite+, 1 TB (price unclear) | **60 requests a minute** for the whole API. No WebDAV on free plans. API on free plans unconfirmed | No: too few requests |
| Zoho WorkDrive | REST | 5 GB | Starter, at least 3 users | Unpaid and unused for 120 days: may be closed. Its terms forbid building a service on Zoho without permission | No |
| Mail.ru Cloud | Undocumented; WebDAV | 8 GB | Not shown | 2 GB largest file on free accounts (rclone) | No |
| Jottacloud | Undocumented | 5 GB | Home 1 TB, 79 NOK/month | Unused for a year: may be closed | No |
| Internxt | Command line and WebDAV, top plan only | 1 GB | Essential 1 TB, €9.99/month | — | No |
| Icedrive | None; WebDAV closed to new users from 2026-04-15 | 10 GB | Pro 2 TB, $8.99/month | Its terms forbid robots and several free accounts | No |
| Sync.com | None | 5 GB | 2 TB, $8/month yearly | Its terms forbid automated access | No |
| Tresorit | None on personal plans | 3 GB | Personal Lite, 50 GB | 500 MB largest file | No |
| MediaFire | REST (new apps unclear) | 10 GB, with ads | Pro 1 TB | Its terms forbid robots; it says it isn't a backup service | No |
| OpenDrive | REST | 5 GB | Unlimited, $12.95/month | Free plan: 1 GB a day at 200 KB/s (unconfirmed). Unused for 90 days: may be removed | No: too slow when free |
| TeraBox | None official | "1 TB" | 2 TB, $3.49/month (unconfirmed) | Its terms couldn't be read | No |
| Degoo | None | 20 GB | Pro 500 GB, $2.99/month | Its terms forbid reverse engineering. Unused for 90 days: removed | No |

Most of these don't publish their request limits. A **WebDAV driver** would
open Koofr, MagentaCLOUD, Nextcloud hosts, HiDrive and the Hetzner Storage
Box. An **SFTP driver** would open rsync.net, HiDrive and the Hetzner
Storage Box.

Sources:

- pCloud: https://help.pcloud.com/article/plan-details,
  https://docs.pcloud.com/, https://help.pcloud.com/article/account-inactivity,
  https://help.pcloud.com/article/terms-of-service, https://rclone.org/pcloud/
- Koofr: https://koofr.eu/pricing/, https://koofr.eu/tos/,
  https://koofr.eu/help/privacy-and-safety-on-koofr/what-happens-if-my-account-is-inactive/,
  https://rclone.org/koofr/
- Yandex Disk: https://yandex.com/support/disk/enlarge/disk-space.html,
  https://yandex.ru/legal/disk_api/, https://yandex.com/support/disk/webdav.html,
  https://yandex.com/support/disk/uploading.html,
  https://www.yandex.com/support/disk/auth.html
- Filen: https://filen.io/pricing, https://docs.filen.io/docs/api,
  https://filen.io/hub/an-update-on-free-account-creation/, https://filen.io/terms
- MagentaCLOUD: https://www.telekom.de/agb/downloads/56625.pdf
- Nextcloud hosts: https://nextcloud.com/sign-up/, https://tab.digital/
- STRATO HiDrive: https://www.strato.de/online-speicher/hidrive,
  https://developer.hidrive.com/get-api-key/, https://rclone.org/hidrive/
- Infomaniak: https://www.infomaniak.com/en/support/faq/2485/my-ksuite-compare-the-features-and-limits-of-the-free-and-paid-plans,
  https://www.infomaniak.com/en/support/faq/2581/infomaniak-api-discover-features-rest-protocol-and-usage-limits,
  https://www.infomaniak.com/en/support/faq/2409/kdrive-connect-via-the-webdav-protocol-to-access-files-remotely
- Zoho: https://www.zoho.com/workdrive/pricing.html, https://www.zoho.com/terms.html,
  https://rclone.org/zoho/
- Mail.ru: https://help.mail.ru/cloud/size/storage/, https://rclone.org/mailru/
- Jottacloud: https://www.jottacloud.com/en/pricing.html,
  https://jottacloud.com/en/terms-conditions, https://rclone.org/jottacloud/
- Internxt: https://internxt.com/pricing,
  https://help.internxt.com/en/articles/13430180-how-to-set-up-native-rclone-support-for-internxt-drive
- Icedrive: https://icedrive.net/plans,
  https://icedrive.net/help/account/does-icedrive-support-webdav,
  https://icedrive.net/legal/terms-of-service
- Sync.com: https://www.sync.com/free-cloud-storage-from-trial/,
  https://www.sync.com/terms/
- Tresorit: https://tresorit.com/pricing/basic,
  https://support.tresorit.com/hc/en-us/articles/33971802915858-Tresorit-API
- MediaFire: https://www.mediafire.com/upgrade/,
  https://www.mediafire.com/policies/terms_of_service.php
- OpenDrive (its site refused automated reads): https://www.opendrive.com/pricing,
  https://rclone.org/opendrive/
- TeraBox: https://www.techradar.com/reviews/terabox-cloud-storage
- Degoo: https://degoo.com/, https://degoo.com/terms

## Big object storage

| Service | Speaks S3 | Free | After the free part | Downloads | Watch out for |
|---|---|---|---|---|---|
| Cloudflare R2 | Yes | **10 GB, 1 million writes and 10 million reads a month, for good** | $0.015/GB/month. $0.0185 for accounts opened from 2027-01-01, and for everyone from 2027-03-15 | Free | One write a second to the same name. TritonDrive rewrites a name only for the pool's small record and key slots, and rarely |
| Backblaze B2 | Yes | **10 GB, for good, no card** | $6.95/TB/month; requests free since 2026-05-01 | Free up to 3× what you store, then $0.01/GB | **Keeps every version by default**: see below. 500 requests a second for new accounts |
| Oracle Cloud | Yes | **20 GB, 50,000 requests a month and 10 TB of downloads, for good**, in your home region | $0.0255/GB/month | 10 TB a month free | Card needed to sign up. One free account per person. Idle for 30 days: may be closed. Over 20 GB when the trial ends: every object deleted |
| Google Cloud Storage | Yes (HMAC keys) | 5 GB, 5,000 writes and 50,000 reads a month, in three US regions | About $0.020/GiB/month | $0.12/GiB past 100 GB | Needs a paid billing account to keep it after the trial. **Keeps deleted objects 7 days and bills them** |
| Amazon S3 | Yes | None for accounts opened from 2025-07-15: $100–200 in credits. A *Free plan* account closes after 6 months | $0.023/GB/month; $0.005 per 1,000 writes | $0.09/GB past 100 GB | Credits for one account per person |
| IBM Cloud | Yes | 5 GB for 12 months; card needed | About $0.023/GB/month (unconfirmed) | About $0.09/GB | The old free *Lite* plan is withdrawn |
| Wasabi | Yes | Trial only: 100 GB for 30 days, or 10 GB for 14 days with a free-mail address. Data deleted when it ends | $7.99/TB/month, at least 1 TB billed | Free while under what you store | **Every object billed for 90 days**, so each replaced block costs three months |
| Azure Blob | **No** | $200 for 30 days, then about 5 GB for 12 months (unconfirmed) | $0.0208/GB/month | $0.087/GB past 100 GB | Needs its own driver. Card needed. Unused for 12 months: blocked, then deleted |

Sources:

- Cloudflare R2: https://developers.cloudflare.com/r2/pricing/,
  https://developers.cloudflare.com/r2/platform/limits/,
  https://developers.cloudflare.com/r2/api/s3/api/
- Backblaze B2: https://www.backblaze.com/cloud-storage/pricing,
  https://www.backblaze.com/cloud-storage/transaction-pricing,
  https://www.backblaze.com/docs/cloud-storage-rate-limits,
  https://www.backblaze.com/apidocs/introduction-to-the-s3-compatible-api
- Oracle: https://docs.oracle.com/en-us/iaas/Content/FreeTier/freetier_topic-Always_Free_Resources.htm,
  https://www.oracle.com/cloud/free/faq/,
  https://docs.oracle.com/en-us/iaas/Content/Object/Tasks/s3compatibleapi.htm
- Google Cloud Storage: https://cloud.google.com/storage/pricing,
  https://docs.cloud.google.com/free/docs/free-cloud-features,
  https://docs.cloud.google.com/storage/docs/soft-delete,
  https://docs.cloud.google.com/storage/docs/request-rate
- Amazon S3: https://aws.amazon.com/free/, https://aws.amazon.com/free/terms,
  https://aws.amazon.com/s3/pricing/,
  https://docs.aws.amazon.com/AmazonS3/latest/userguide/optimizing-performance.html
- IBM: https://cloud.ibm.com/docs/cloud-object-storage?topic=cloud-object-storage-billing,
  https://www.ibm.com/cloud/free
- Wasabi: https://wasabi.com/try-free, https://wasabi.com/pricing/faq,
  https://docs.wasabi.com/docs/trial-data-limit
- Azure: https://azure.microsoft.com/en-us/pricing/purchase-options/azure-account,
  https://learn.microsoft.com/en-us/azure/storage/common/scalability-targets-standard-account,
  https://learn.microsoft.com/en-us/azure/cost-management-billing/manage/avoid-unused-subscriptions

## Other S3 services

All of these speak S3, so TritonDrive can use them today. None has been
tried with TritonDrive itself, and none gives storage free for good apart
from Filebase and perhaps IDrive e2.

| Service | Free | Cheapest paid | Downloads | Limits that matter |
|---|---|---|---|---|
| IDrive e2 | "10 GB free" (how long, and whether a card is needed, not given) | $6/TB/month, at least 1 TB billed | Free up to 3× what you store, then $0.01/GB | No request fees; request limits not published |
| Filebase | 5 GB, 100,000 writes and 1 million reads a month, for good | $7.50/month for 500 GB, then $0.015/GB | Free | 500 requests a second per account |
| Storj | 30-day trial, no card | $7/TB/month, $5/month at least | $7/TB | **Every object billed for 30 days**; objects under 50 kB billed as 50 kB. 100 listing and other requests a second per project; one write a second to the same name |
| Scaleway | 750 GB for 90 days, new organisations only | About €0.016/GB/month (unconfirmed) | €0.01/GB; 75 GB a month free (unconfirmed) | Has a write limit; number not published. Don't use its Glacier class |
| Impossible Cloud | 5 TB for 30 days, no card | €7.99/TB/month | Free while under what you store | A name can't sit "inside" another (`a/b` and `a/b/c`): TritonDrive's names never do |
| Synology C2 | 30-day trial | $7.99/TB/month (older page) | Free up to what you store | Now "C2 OneStorage" (since 2026-06-22); current plans unclear |
| OVHcloud | $200 credit for 90 days | About $0.008/GiB/month (Standard) | Free since 2026-01-01 | 300 writes and 900 reads a second per bucket. Avoid its Infrequent Access and archive classes |
| DigitalOcean Spaces | None | $5/month: 250 GiB and 1 TiB of downloads | $0.01/GiB past 1 TiB | 800 requests a second per bucket. DigitalOcean says it doesn't support paged listing: untested |
| Akamai (Linode) | None | $5/month: 250 GB, then $0.02/GB | 1 TB a month, then $0.005/GB | 750 requests a second per bucket |
| Hetzner Object Storage | None | €6.49/month: 1 TB and 1 TB of downloads | About €1/TB past 1 TB (unconfirmed) | 750 requests a second per bucket and per address. Objects under 64 KB billed as 64 KB |
| Contabo | None; its customers only | €2.49/month per 250 GB | Free | 250 requests a second. **10 MB/s by default** |
| Exoscale | None | About €0.02/GiB/month | €0.02/GiB | Objects under 128 KiB billed as 128 KiB |
| Vultr | None | $18/month: 1 TB and 1 TB of downloads | $0.01/GB past 1 TB | 800 requests a second (Standard) |

**Gone:** Tebi. Its site is a parked domain; others report it closed at
the end of March 2026.

Sources:

- IDrive e2: https://www.idrive.com/s3-storage-e2/pricing,
  https://www.idrive.com/s3-storage-e2/faq-pricing
- Filebase: https://filebase.com/pricing/, https://filebase.com/docs/s3-api/rate-limits,
  https://filebase.com/docs/s3-api/compatibility-matrix
- Storj: https://www.storj.io/pricing, https://storj.dev/dcs/pricing/simplified,
  https://storj.dev/dcs/concepts/limits, https://storj.dev/dcs/api/s3/s3-compatibility
- Scaleway (its site refused automated reads; figures from its public price
  catalogue and documentation source):
  https://raw.githubusercontent.com/scaleway/docs-content/main/pages/object-storage/faq.mdx
- Impossible Cloud: https://www.impossiblecloud.com/pricing,
  https://docs.impossiblecloud.com/impossible-cloud-help/impossible-cloud-storage-guide/buckets-and-objects/limitations.md
- Synology: https://www.synology.com/en-global/company/news/article/onestorage/,
  https://c2.synology.com/object-storage/overview
- OVHcloud: https://us.ovhcloud.com/public-cloud/object-storage/,
  https://docs.ovhcloud.com/en/guides/storage-and-backup/object-storage/s3-limitations
- DigitalOcean: https://docs.digitalocean.com/products/spaces/details/pricing/,
  https://docs.digitalocean.com/products/spaces/details/limits/
- Akamai: https://www.akamai.com/cloud/pricing/object-storage,
  https://techdocs.akamai.com/cloud-computing/docs/object-storage-product-limits
- Hetzner: https://www.hetzner.com/storage/object-storage/,
  https://docs.hetzner.com/storage/object-storage/overview/
- Contabo: https://contabo.com/en/object-storage/
- Exoscale: https://www.exoscale.com/pricing/,
  https://community.exoscale.com/product/storage/object-storage/service-boundaries/limits-and-quotas/
- Vultr: https://docs.vultr.com/support/platform/billing/how-is-object-storage-billed,
  https://docs.vultr.com/products/storage/object-storage/limits
- Tebi: https://tebi.io/

## Setting up an S3 service

- **Backblaze B2** keeps every older version of an object for good unless
  the bucket says otherwise, and bills them. A delete by name removes only
  the newest version. TritonDrive writes most names once, but rewrites the
  pool's record and key slots, whose old versions would pile up. Whether a
  delete over S3 removes an object or only hides it isn't stated. Set the
  bucket's lifecycle to *Keep only the last version* to be safe. Use an
  application key: the master key doesn't work over S3.
- **Google Cloud Storage** keeps deleted objects for 7 days and bills them.
  Set the bucket's soft-delete retention to 0. Make HMAC keys under
  *Settings → Interoperability*; the endpoint is `storage.googleapis.com`.
- **Wasabi** bills every object for 90 days, and **Storj** for 30, however
  soon it's deleted. That's fine for a pool that mostly grows, and costly
  for one whose files change a lot.
- **Oracle Cloud**: the endpoint is
  `<namespace>.compat.objectstorage.<region>.oci.customer-oci.com`; turn on
  *Path-style requests*. Make a *Customer Secret Key* for the access key
  and secret.
- **Cloudflare R2**: the endpoint is
  `<account id>.r2.cloudflarestorage.com`, region `auto`.
- Use the **standard class** everywhere. Archive classes (Glacier, Archive,
  Cold Archive) need a restore before a read. Infrequent-access classes
  bill every object for 30 days or more.
- S3 can't say how big a bucket may get, so give each S3 account a size in
  TritonDrive. For a free tier, use the free amount, so the pool never
  stores more than you get free.

## Storage boxes

| Service | Speaks | Free | Cheapest paid | TritonDrive |
|---|---|---|---|---|
| Hetzner Storage Box | SFTP, SMB, WebDAV, FTP, rsync | None | BX11: 1 TB for €3.20/month; no traffic charge | Mount: over SMB, as a folder (not tried). Up to 10 connections at once |
| rsync.net | SFTP | None | 1.5¢/GB/month, 800 GB at least (about $12/month); no download fees | Could add: needs an SFTP driver |
| BorgBase | Borg, restic | 10 GB and 2 repositories, for good | 250 GB for $30 a year | No: backup repositories, not file storage |
| Synology C2 Storage | Synology's backup apps only | — | — | No: no open protocol |

Sources: https://docs.hetzner.com/storage/storage-box/general/,
https://www.hetzner.com/storage/storage-box/,
https://www.rsync.net/pricing.html, https://www.borgbase.com/,
https://docs.borgbase.com/pricing

## Running your own S3 server

- **MinIO**: its free community edition was archived on 2026-04-25 and
  ships no ready-made programs any more. The free edition of its successor
  runs on one machine only and isn't open source.
  https://github.com/minio/minio
- **Garage**: open source, small, spreads across sites. Has everything
  TritonDrive uses.
  https://garagehq.deuxfleurs.fr/documentation/reference-manual/s3-compatibility/
- **SeaweedFS**: open source. https://github.com/seaweedfs/seaweedfs
- **Ceph RGW**: the fullest S3, and the heaviest to run.
  https://docs.ceph.com/en/latest/radosgw/s3/

## Least sure of

- **MEGA**: every number. MEGA's sites refused automated reads.
- **Scaleway**: every number. Its site refused automated reads.
- **Azure**'s free Blob amount, and **IBM**'s current prices.
- **OneDrive**: Microsoft's agreement says sign in once a year; its
  support page says two. Whether an app's use counts.
- **Google Drive**: whether the 750 GB a day applies to free accounts as
  well as Workspace (rclone says it does), and the Standard tier's limits
  from 2027-04-01.
- **Backblaze B2**: whether free accounts with no card still have daily
  request caps now that requests are free, and whether a delete over S3
  removes an object or only hides it.
- **Oracle Cloud**: what happens past 50,000 requests a month on a free
  account, and whether its S3 reads parts of objects (TritonDrive needs
  this).
- **DigitalOcean**: whether paged listing works.
- **pCloud, OpenDrive, TeraBox, Tresorit**: prices and limits from others
  or old pages.

TritonDrive's own tests run against stand-ins for Google Drive, OneDrive
and S3. Measuring against real accounts is still to do (AGENTS.md, *Not
done yet*).
