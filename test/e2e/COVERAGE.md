# End-to-end coverage: what is needed, what is there, what to write next

**Status:** draft, 2026-12-11, from the checkout at `70ca8d4` and the work
not yet committed on it. Written by reading the code and the tests; nothing
was run. [How far to trust this](#how-far-to-trust-this) says what that
leaves open.

This is the list of everything a person can do with TritonDrive, or have
happen to them, that an end-to-end test should check; what checks each today;
and the scenarios to write for the rest, in an order. [README.md](README.md)
says how the bench runs and [PLAN.md](PLAN.md) how it was designed; this file
is what it does not cover yet.

The detail is in [`coverage/`](coverage/), one file an area, one row a
behaviour:

| File | Area | Rows |
| --- | --- | --- |
| [01](coverage/01-smb-nfs.md) | SMB and NFS shares | 139 behaviours |
| [02](coverage/02-webdav-sftp-s3-disks.md) | WebDAV, SFTP, S3 and disks over NVMe/TCP | 157 behaviours |
| [03](coverage/03-files-across-protocols.md) | Files across protocols: operations, names, links, attributes, ACLs, locks, quotas | 160 behaviours, and the protocol matrices |
| [04](coverage/04-volumes-shares-snapshots-browser.md) | Volumes, shares, snapshots, the file browser, public links | 205 behaviours |
| [05](coverage/05-pool-accounts-encryption.md) | The pool, cloud accounts and encryption | 193 behaviours, and cloud conditions by provider |
| [06](coverage/06-sign-in-users-security.md) | Sign-in, users, security, alerts, the activity log | 251 behaviours |
| [07](coverage/07-api-routes.md) | The HTTP API, route by route | 187 routes |
| [08](coverage/08-daemon-operations.md) | The daemon: settings, start and stop, upgrades, images, Kubernetes, CI, the clock | 168 behaviours, 50 settings |
| [09](coverage/09-web-app.md) | The web app in a browser | 222 journeys |
| [10](coverage/10-scenarios-to-write.md) | Every proposed scenario, by suite, with the gaps it closes | 615 new, 30 to extend |

## How to read it

**Tiers.** Only the first is end to end. The others are named so a gap that
has good cover below is told from one that has none.

| Tier | What | Where |
| --- | --- | --- |
| **B** | The bench: a tritond container built from the checkout, cloudsim's cloud accounts, real clients, from outside | `test/e2e/scenarios`, `test/e2e/runner` |
| D | The whole daemon in one process | `src/cmd/tritond/*_test.go` (14 tests) |
| K | A real kernel or third-party client (Samba, `mount -t nfs`, a FUSE mount, `nvme connect`) against an adapter in process, over an in-memory pool | the `shares` and `disks` compose services |
| S | The control plane in process, over folder accounts | `src/internal/server`, `src/internal/adapter/httpapi` |
| U | Other in-process tests | everything else under `src/` |
| W | The web app's components against a fake API | `web/src/**/*.test.ts(x)` |

**Statuses.** *Covered*: a bench scenario checks it from outside. *Partial*:
the bench touches it and leaves out a variant or an outcome that matters; the
row says which. *Below only*: no bench scenario, in-process tests cover it.
*None*: no test found at any tier.

**IDs** (`SNAP-17`, `FS-102`) are stable names for rows, so a scenario can
say which gaps it closes. `(unverified)` marks what was not confirmed in code.

## What is there today

135 scenarios in the bench, and when each runs:

| Suite | Scenarios | Runs |
| --- | --- | --- |
| smoke | 35 | Every push and pull request; a release waits for it |
| pool | 8 | Weekly; holds no release back |
| losses | 12 | Weekly |
| recovery | 10 | Weekly |
| k8s | 2 | Weekly |
| conformance | the drivers' `TestCloudsim` | Weekly |
| speed, with browsing | 68 | **By hand only: no workflow runs it** |

Below the bench: the daemon's own end-to-end tests (`TestNASEndToEnd`,
`TestS3EndToEnd`, `TestNVMeServed` and eleven more), and the `shares` service's
tests with real Samba and Linux's own NFS and FUSE clients. They are strong,
and they are where most of TritonDrive's behaviour is proved. They are not the
built image with real clouds under it.

## The numbers

1,273 behaviours outside the web app:

| Area | Behaviours | Covered | Partial | Below only | None |
| --- | --- | --- | --- | --- | --- |
| 1. SMB and NFS shares | 139 | 34 | 8 | 78 | 19 |
| 2. WebDAV, SFTP, S3, disks | 157 | 32 | 22 | 74 | 29 |
| 3. Files across protocols | 160 | 12 | 39 | 89 | 20 |
| 4. Volumes, shares, snapshots, file browser | 205 | 50 | 24 | 115 | 16 |
| 5. Pool, accounts, encryption | 193 | 61 | 14 | 111 | 7 |
| 6. Sign-in, users, security | 251 | 78 | 12 | 140 | 21 |
| 8. The daemon and its operation | 168 | 27 | 18 | 57 | 66 |
| **All** | **1,273** | **294** (23%) | **137** (11%) | **664** (52%) | **178** (14%) |

- Of the 294 covered, about **146 are checked on every push**, 138 weekly,
  and 10 only when someone runs the speed suite.
- **The API**: 187 routes. The bench calls 125 and checks what they did, calls
  5 only to clean up, and **never calls 57**.
- **Settings**: of 50 environment variables, 8 are covered from outside, 12
  partly, 24 only in process, and 6 have no test at any tier.
- **The web app**: 222 journeys. 199 have a component test, 134 have the bench
  under their API, 15 have neither, and **none is ever run in a browser**.
- Whole groups with nothing from outside: volume snapshots and restores (0 of
  40), permissions and groups (0 of 15), upgrades (0 of 19), sign-in through
  an OpenID Connect provider (0 of 15).

## What the study found

The gaps that are not one missing scenario but a shape in the coverage.

1. **The cross-protocol checks run in no workflow.** `run.sh` gives
   `TestBrowseAcrossFrom*` (a file written with one client, read with the
   other five) and `TestSpeedReread*` to the speed suite, which CI and the
   weekly bench leave out. On a schedule, NFS 3 and NFS 4.1 meet no protocol
   but the web app. So do every ranged read over WebDAV and S3, every listing,
   davfs2, rclone over WebDAV and SFTP, and S3 multipart uploads.
2. **A scenario that skips is reported as passed.** `Bench.Start` records
   `Passed = !t.Failed()` (`runner/measure.go`), and a skip is not a failure.
   Without `nvme-tcp` in the host's kernel `TestSmokeDiskOneMachineAtATime`
   shows as passed and `TestSmokeNVMeKernel` is missing from the report. CI
   notes a missing module and goes on. The `disks` compose service is in no CI
   job.
3. **No real client renames, truncates, appends or deletes.** Over SMB, NFS,
   SFTP and S3 the bench writes whole files, reads them, lists them. Renames,
   a file replaced by a rename, a shorter overwrite, appends, deletes and
   removed folders are never done from outside; fio's bytes are not checked.
4. **Locks never meet a second real protocol, at any tier.** The bench's one
   lock refusal is WebDAV against WebDAV. In every in-process test of locks
   across protocols one side is real and the other a `vfs` call stamped with
   the other protocol's name.
5. **Snapshots are untested from outside**: taking one, browsing it, the
   hidden folder over any protocol, Previous Versions, locks, the schedule,
   and every kind of restore, the answer to ransomware. The node's own
   schedule loop has no test at any tier.
6. **Permissions, owners, groups, links and attributes** never appear in the
   bench: not an ACL set in the web app and held by Samba or SFTP, not a
   symbolic link refused out of its share, not a hard link, not `setfattr`.
   The client image has `attr` and `nfs4-acl-tools`, unused.
7. **Recovery is tested on one path.** Every account present, a snapshot
   asked for by hand, a recovery key, the right one, after a rotation that
   ran to its end. Never a passphrase, a wrong or removed key, an account
   gone, no snapshot or a damaged one, the scheduled snapshot, a kill or a
   lost machine during a rotation.
8. **The ways back in are tested in process only**: unlocking a node with a
   recovery key or passphrase, opening a private volume with one, the
   *Administrator* level through a restart, *Recovery key only*, the
   `TD_SECURITY_LEVEL` settings, and `tritond login-link` in the image.
9. **No upgrade is tested, and every passing push is a release.** No test
   starts the build on data an earlier release wrote. The placement database
   has no upgrade test; the other two are seeded at two schema versions each.
10. **Half of cloudsim is unused.** Scenarios set five conditions (daily
    upload, quota, throttle, upload bandwidth, recycle-only) and one outage
    kind (hang, on S3). Never `errors`, `resets`, `hangs`, `rpm`, an outage
    that refuses or answers errors, or `stale`. OneDrive accounts and disks
    are never damaged or wiped, and Drive and OneDrive never go down. The
    matrix is in [05](coverage/05-pool-accounts-encryption.md), section 5.1.
11. **Crashes are tested for three writers.** `TestLossKilledMidUpload`
    writes over WebDAV, S3 and NFS 4.2 and checks acknowledged files only.
    Not SMB, SFTP, NFS 3 or 4.1, a multipart upload, a half file left under
    its final name, or a stop under load (the bench's one graceful stop comes
    after everything is flushed).
12. **A full volume or a full pool is never reached.** No volume has a size
    limit in the bench. The error each client then shows, and that the old
    file survives a refused overwrite, are untested from outside; over
    WebDAV, NFS 4 and S3 at no tier.
13. **Nothing on the wire or at rest is looked at.** HTTPS is served by no
    test at any tier. Nothing reads the session cookie's flags, searches the
    kept logs for the run's secrets, or looks inside cloudsim's stores for
    plaintext or for objects outside the pool's prefix.
14. **Time is out of reach.** The grace before released blocks are deleted is
    at least an hour (`max(time.Hour, 3*SnapshotEvery)`, `server/pool.go`),
    with no setting. Snapshot schedules, sweeps, daily limits at midnight
    UTC, alert repeats and expiries run only under test clocks. There is no
    soak.
15. **No browser.** The built app, served by a real tritond, is opened by
    nothing: redirects through Google and Microsoft, real uploads and
    downloads, previews, the setup wizard, the locked page, the public link
    page.

## The plan

Five stages. Each row names the scenarios (from the detail tables, where each
is described) and the gaps they close. [10](coverage/10-scenarios-to-write.md)
is the full list.

### Stage 0: make what exists count

Small changes to the bench and CI, before any new scenario.

| # | Change | Why |
| --- | --- | --- |
| 0.1 | Record a skipped scenario as skipped in the report; fail a CI run on a skip it did not expect | Finding 2 (CI-05, CI-12) |
| 0.2 | Move `TestBrowseAcrossFrom*` and `TestSpeedReread*` into a suite a workflow runs, at a small scale: they check bytes, not speed | Finding 1 (FS-44, FS-45, FS-48, FS-49) |
| 0.3 | Load `nfs`, `nfsv4` and `nvme-tcp` where the `shares` service and the bench run in CI, add the `disks` service to a job, and fail when a module is missing | CI-02, CI-05, CI-06 |
| 0.4 | At the end of every suite, search the kept logs (tritond, cloudsim, the CSI driver) for every secret in `bench.json` | SEC-65, OBS-26, K8S-22 |
| 0.5 | Parse the saved `tritond-metrics.txt` and check a few families against the run | OBS-02 |
| 0.6 | Decide which weekly suites a release should wait for. Kill recovery, locked starts, imports and lost blocks hold nothing back today | CI-07 to CI-09, CI-11 |

### Stage 1: what the bench needs first

Tooling that many scenarios below wait on. Each is its own piece of work.

| Need | Unlocks |
| --- | --- |
| **Shorter waits or a movable clock** for the node: the grace before deletes, the metadata snapshot interval, maintenance times, trash and idle-upload ages, alert waits. Either test-only settings or a clock the bench moves (libfaketime in a bench image). A design choice: an ADR | Stage C3; SNAP-25 to SNAP-27, BRW-30, FS-149, POOL-89 to POOL-95, the TIME rows |
| **cloudsim: list, search and plant objects** by prefix; a "swap two objects" fault; undoing a delete; an S3 key confined to a prefix | POOL-123 to POOL-127, KEY-19, KEY-20, POOL-58 |
| **Compose overrides for tritond's settings**: a TLS certificate, `TD_SECURITY_LEVEL` / `TD_UNLOCK_ALSO` / `TD_TANG`, `TD_KEK`, a small `TD_CACHE_SIZE`, a size-limited data volume, an empty data volume for first setup | B4, B7, A6 |
| **A second client container**, at another address | Lock contention, NFS network rules, two SMB users (B1, B3) |
| **Client image**: run `rpc.statd` (NFS 3 without `nolock`); an SMB client that can hold locks, leases and change notifications (impacket, as the `shares` tests use); confirm `smbcacls` and `rpcclient` are there | NFS-04, NFS-48, SMB-49 to SMB-60 |
| **An OpenID Connect provider** on the bench, as cloudsim plays Google and Microsoft | B8 |
| **An SMTP sink and an ntfy receiver** in the runner | ALERT-02 to ALERT-04 |
| **The last release's image**, pulled by the bench | A8 |
| **A browser** (Playwright) on the bench network, trusting cloudsim's CA | Stage D |

Windows' and macOS's own clients stay out of reach in containers, as PLAN.md
says.

### Stage A: nothing is lost

| # | Package | Scenarios | Closes | Needs |
| --- | --- | --- | --- | --- |
| A1 | **Snapshots and restores** | `TestSmokeSnapshotBrowse`, `TestSmokeSnapshotRestore`, `TestSmokeSnapshotRestoreVolume`, `TestSmokeSnapshotLocked`, `TestSmokeSnapshotDeleted`, `TestSmokeSnapshotsWebDAVAndSFTP`, `TestSharesSMBPreviousVersions`, `TestLossesSnapshotOutlivesItsFiles`, `TestSmokeSnapshotSchedule`; extend `TestRecoveryFromTheClouds` | SNAP-01 to SNAP-40, SMB-43 to SMB-47, NFS-46, DAV-33, SFTP-24, S3-40, VOL-16, VOL-27 | The schedule's pruning and a lock running out need the clock |
| A2 | **Everyday operations over every protocol, and every pair** | `TestSmokeWebDAVEveryMethod`, `TestSmokeSFTPFileOperations`, `TestSmokeNFSFileOperations`, `TestSmokeS3Objects`, `TestSmokeS3Deletes`, `TestFilesOverwriteShorter<Client>` and its kin, `TestAcrossEveryPair`, `TestAcrossNames…`, `TestAcrossTimesAgree`, `TestFilesHiddenAreas` | FS-04 to FS-12, FS-15, FS-27 to FS-33, FS-35, FS-37 to FS-41, FS-44, FS-45, FS-48 to FS-50, FS-52, SMB-27 to SMB-29, NFS-24 to NFS-26, DAV-05 to DAV-07, DAV-09, DAV-10, DAV-13, DAV-14, DAV-21, SFTP-10 to SFTP-14, SFTP-18, S3-24 to S3-29, S3-32, S3-33 | Nothing new |
| A3 | **Writes through a kill or a stop** | extend `TestLossKilledMidUpload` (SFTP, unacknowledged files); `TestLossKilledMidSMBWrite`, `TestLossSmbdKilled`, `TestLossKilledMidNFSWrite`, `TestLossStoppedMidNFSWrite`, `TestLossKilledMidMultipart`, `TestRecoveryS3MultipartThroughARestart`, `TestRecoveryStopUnderLoad`, `TestRecoveryDiskKilledMidWrite`, `TestRecoveryDiskThroughARestart`, `TestRecoveryDiskReadCold` | SMB-19, SMB-32, SMB-53, NFS-28, NFS-30, NFS-32, DAV-38, SFTP-26, SFTP-28, S3-42, S3-44, S3-45, S3-50, S3-51, OPS-16 to OPS-21, NVME-13 to NVME-15, NVME-26 to NVME-28, FS-114 | `nvme-tcp` for the disks |
| A4 | **A full volume and a full pool** | `TestSmokeVolumeQuota`, `TestSmokeQuotaOverEveryProtocol`, `TestSharesSMBQuota`, `TestSharesNFSQuota`, `TestPoolFull`, `TestPoolFillsUpToTheReserve`, `TestPoolAccountSizeLowered` | VOL-04, VOL-05, SNAP-21, SNAP-29, BRW-31, BRW-49, SMB-31, NFS-37 to NFS-39, FS-120 to FS-123, FS-127, DAV-35, S3-37, POOL-82 to POOL-84, ACC-17 | Nothing new |
| A5 | **Recovery on the other paths** | `TestRecoveryWithAPassphrase`, `TestRecoveryWithAnAccountGone`, `TestRecoveryWithoutASnapshot`, `TestRecoverySnapshotDamaged`, `TestRecoverySnapshotsOnSchedule`, `TestRecoveryAfterACleanStop`, `TestRecoveryAccountsUnderOtherNames`, `TestRecoveryTwoPoolsOnTheSameAccounts`, `TestRecoveryRemovedKeyOpensNothing`, `TestRecoveryRotationThroughAKill`, `TestRecoveryRotationWhileWriting`, `TestRecoveryRotationThenARestart`, `TestRecoveryTamperedKeySlots`, `TestRecoveryDatabasesLostKeysKept` | POOL-87, POOL-88, POOL-113 to POOL-122, KEY-09, KEY-12, KEY-14 to KEY-18, UPG-16 to UPG-19, OPS-29 | A shorter snapshot interval for the scheduled one |
| A6 | **The node's own disk**: small files that exist only there, a cache lost or corrupted, a full disk, every account down | `TestLossCacheLostBeforeUpload`, `TestLossCacheCorrupted`, `TestLossEveryAccountDown`, `TestLossSmallFilesWaitWhileAccountsAreDown`, `TestLossLocalDiskFull`, `TestLossDataDirectoryFull`, `TestRecoveryWriteLogDamaged`; in process `TestOpenDamagedDatabases`, `TestKeySlotsFileDamaged` | POOL-97, POOL-99, POOL-100, POOL-102 to POOL-107, OPS-28, OPS-32 to OPS-35 | A size-limited data volume |
| A7 | **Cloud faults not yet applied** | `TestLossCorruptedBytesOnEveryKind`, `TestLossCorruptBeyondTolerance`, `TestLossSwappedObjects`, `TestLossOneDriveAccountWiped`, `TestLossDiskWiped`, `TestLossS3AccountWiped`, `TestLossDriveAccountDownDuringUploads`, `TestLossOneDriveAccountDownDuringUploads`, `TestLossAccountRefusingConnections`, `TestLossAccountAnsweringErrors`, `TestLossFlakyAccounts`, `TestLossRequestsPerMinuteLimit`, `TestLossRestartWithAnAccountDown`, `TestLossOneDriveAccountShrinks`, `TestLossDiskUnplugged` | POOL-22, POOL-35 to POOL-39, POOL-41, POOL-44, POOL-56, POOL-58, POOL-59, POOL-115, KEY-19, KEY-20, the empty cells of section 5.1 | The swap fault for one |
| A8 | **Upgrades** | `TestUpgradeFromLastRelease`, `TestRecoveryContainerReplaced`; in process `TestEveryMigrationKeepsRows`, `TestPlacementsFromEachSchema`, `TestMigrationInterrupted`, `TestNewerDataDirectoryRefused` | UPG-01 to UPG-15 | The last release's image |
| A9 | **Two clients at once, across protocols** | `TestAcrossTwoWriters`, `TestAcrossTwoWritersApart`, `TestAcrossWriteWhileReading`, `TestAcrossDeleteWhileOpen`, `TestAcrossRenameWhileOpen`, `TestAcrossUnfinishedWrites` | FS-129 to FS-133, FS-136 | Nothing new |

### Stage B: nobody gets in who shouldn't, and the owner always can

| # | Package | Scenarios | Closes | Needs |
| --- | --- | --- | --- | --- |
| B1 | **Locks across protocols**, both ends real | `TestAcrossLocksSMB`, `TestAcrossLocksWebDAV`, `TestAcrossLocksNFS4`, `TestAcrossLocksNFS3`, `TestAcrossLockAgainstLock`, `TestAcrossLocksReleasedByAdmin`, `TestAcrossLocksThroughARestart`, `TestSharesSMBLocks`, `TestSharesNFSLocks`, `TestSharesNFS3WithLocks`, `TestSmokeWebDAVLockReleased`, `TestLossNFSLockNeverReclaimed` | FS-102 to FS-110, FS-112, FS-113, NFS-04, NFS-48, NFS-49, NFS-51 to NFS-56, SMB-49 to SMB-52, DAV-16 to DAV-20 | `rpc.statd`, an SMB lock client, a second client |
| B2 | **Permissions, owners, groups, links, attributes** | `TestSmokePermissionsEnforced`, `TestSmokePermissionsDialog`, `TestSmokeGroups`, `TestAcrossACLSetInTheWebApp`, `TestAcrossACLSetOverSMB`, `TestAcrossACLSetOverNFS4`, `TestAcrossACLInheritance`, `TestAcrossACLDeny`, `TestAcrossSymlinksStayInTheShare`, `TestSharesSMBAttributes`; extend `TestRecoveryFromTheClouds` (they come with the pool) | PERM-01 to PERM-15, FS-36, FS-66, FS-71, FS-73, FS-80, FS-82, FS-88 to FS-93, FS-95, FS-98, FS-101, USR-20, USR-21, SMB-34, SMB-35, SMB-38 to SMB-42 | `smbcacls` in the client image |
| B3 | **Access taken away, read-only shares, confinement** | `TestSmokeReadOnlyShare`, `TestSmokeShareAccessChanged`, `TestSmokeShareConfined`, `TestSmokeTwoSharesOneVolume`, `TestSmokeShareDeleted`, `TestSmokeShareFolderGone`, `TestSmokeDeleteAUser`, `TestSmokeS3Keys`, `TestSmokeSFTPAccessTakenAwayMidSession`, `TestSharesSMBRefusals`, `TestSharesSMBShareList`, `TestSharesNFSNetworks`, `TestSmokeWebAppUserConfined` | SHR-05, SHR-06, SHR-08, SHR-09, SHR-22, SHR-23, BRW-64, BRW-71, SMB-05 to SMB-10, SMB-12 to SMB-15, SMB-48, NFS-07 to NFS-10, NFS-35, DAV-22, DAV-23, SFTP-07, SFTP-08, SFTP-20 to SFTP-23, S3-02, S3-03, S3-05, S3-09, S3-11 to S3-13, S3-17, USR-03, USR-05, USR-08 to USR-11, USR-13, USR-15, AUTH-10, AUTH-19, NVME-03, NVME-08 | A second client for the NFS networks |
| B4 | **The ways back in** | `TestRecoveryUnlockWithARecoveryKey`, `TestRecoveryAdministratorLevel`, `TestRecoveryUsersUnlock`, `TestRecoveryLevelFromDockerSettings`, `TestRecoveryLoginLink`, `TestRecoveryTangImpostor`, `TestK8sUnlocksALockedNode`; extend `TestRecoveryLevels`, `TestRecoveryTangAfterARestart` | SEC-11, SEC-19, SEC-21, SEC-26, SEC-27, SEC-30, SEC-33, SEC-34, SEC-37 to SEC-41, SEC-52, SEC-54, SEC-56, SEC-60, USR-07, AUTH-24 to AUTH-28, AUTH-86 | The compose overrides |
| B5 | **A locked node and a locked volume, over every protocol** | `TestRecoveryLockedNodeOverEveryProtocol`, `TestRecoveryAppPasswordOpensNothing`, `TestRecoveryAppPasswordAndAPrivateVolume`, `TestSmokeSecondStepGuessing`, `TestSmokeSignInBlockLeavesSMBAndS3`, `TestRecoverySignInBlockAfterARestart`; extend `TestRecoveryPrivateVolumeAfterARestart` (assert each protocol's own error, add S3, SFTP, a disk) | SEC-05, SEC-46, SEC-48 to SEC-51, SMB-61, SMB-63, SMB-64, NFS-67, NFS-69, NFS-71, NFS-74, NFS-75, DAV-29 to DAV-31, SFTP-27, S3-19, NVME-17, AUTH-53, AUTH-56 to AUTH-59, AUTH-61, AUTH-84, AUTH-85 | Nothing new |
| B6 | **A private volume's key when a holder leaves** | `TestRecoveryPrivateVolumeMemberLeaves`, `TestRecoveryPrivateVolumeNewMember`, `TestRecoveryServiceTokenReplaced`, `TestRecoveryTangOptOut` | SEC-14 to SEC-16, SEC-28, USR-12, USR-32 to USR-34 | Nothing new |
| B7 | **Secrets and the wire** | `TestSmokeSessionCookie`, `TestSmokeCSRFHeader`, `TestSmokeUserRefusedAdminRoutes`, `TestSmokeNoSecretsReturned`, `TestSmokeNoSecretsInLogs`, `TestSmokeNoPlaintextInTheClouds`, `TestSmokeSecurityHeaders`, `TestSmokeBehindAProxy`, `TestRecoveryNoSecretsOnDisk`, `TestK8sOverHTTPS`; a `tls` run: `TestTLSServes`, `TestTLSSignIn`; in process `TestHTTPSServed`, `TestSecureCookies` | AUTH-08, AUTH-09, AUTH-20, AUTH-21, SEC-63 to SEC-67, SEC-69, OPS-40 to OPS-44, OPS-47, OPS-48, K8S-13, K8S-22, OBS-26, POOL-123 to POOL-127, ACC-23, ACC-24 | TLS override; cloudsim listing objects |
| B8 | **Sign-in through an OpenID Connect provider** | the fourteen `TestOIDC…` scenarios | AUTH-29 to AUTH-43, AUDIT-16 | A provider on the bench |
| B9 | **Public links after things change** | `TestSmokePublicLinkFollows`, `TestSmokePublicLinkMakerLosesAccess`, `TestSmokePublicLinkGuessing`, `TestRecoveryPublicLinksAfterARestart`; extend `TestSmokePublicLinks`, `TestSmokeVolumeRenamed` | LINK-09, LINK-11 to LINK-28 | Nothing new |

### Stage C: everything else works as the documents say

| # | Package | Scenarios | Closes | Needs |
| --- | --- | --- | --- | --- |
| C1 | **Everyday administration and the file browser**, and most of the 57 routes never called | `TestSmokeShareOptions`, `TestSmokeMyShares`, `TestSmokeVolumeRefusals`, `TestSmokeVolumeUsage`, `TestSmokeVolumeDeleted`, `TestSmokeEmptyTrash`, `TestSmokeBrowserMove`, `TestSmokeBrowserPreview`, `TestSmokeBrowserFileInUse`, `TestSmokeCopyCancelled`, `TestRecoveryCopyThroughARestart`, `TestRecoveryPrivateVolumeRenamed`; the account and pool rows of [05](coverage/05-pool-accounts-encryption.md) (testing before adding, removing an account, speed tests, drains, the profiles offered) | BRW-18, BRW-23, BRW-29, BRW-32, BRW-33, BRW-47, BRW-48, VOL-02, VOL-06, VOL-19, VOL-24 to VOL-26, SHR-02 to SHR-04, SHR-12, SHR-15, SHR-18, SHR-21, ACC-10, ACC-12, ACC-21, ACC-35, ACC-38 to ACC-40, POOL-04, POOL-08, POOL-09, POOL-13 to POOL-19, POOL-72, S3-04, S3-06, the routes of section 7.21 | Nothing new |
| C2 | **Alerts, the activity log, metrics** | `TestRecoveryAlertByEmail`, `TestRecoveryAlertByNtfy`, `TestRecoveryAlertFormats`, `TestRecoveryAlertTriedAgain`, `TestLossAccountUnreachableAlert`, `TestLossLessProtectedAlert`, `TestLossRecordsNotSaved`, `TestSmokeVolumeNearlyFullAlert`, `TestLossAlertNotRepeatedAfterARestart`, `TestSmokeAuditEveryArea`, `TestRecoveryAuditAfterARestart`, `TestSmokeMetricsFollowTheWork` | ALERT-02 to ALERT-04, ALERT-19, ALERT-22 to ALERT-33, AUDIT-05, AUDIT-07, AUDIT-09, AUDIT-11, AUDIT-12, AUDIT-18, AUDIT-20, OBS-05, OBS-06, OBS-08, OBS-10, OBS-13, OBS-15, OBS-18 | The SMTP sink and ntfy receiver; shorter alert waits |
| C3 | **Upkeep on the clock** | `TestPoolDeletedFilesFreeTheClouds`, `TestPoolProtectionChangeFreesOldCopies`, `TestPoolPacksCompacted`, `TestPoolOldSnapshotsGo`, `TestLossChecksRunOnTheirOwn`, `TestLossKilledMidUploadLeavesNoGarbage`, `TestSmokeSnapshotSchedulePrunes`, `TestSmokeTrashSwept`, `TestClockSnapshotSchedule`, `TestSoakMixedWork`, `TestSoakSmallMachine`, `TestSoakManyConnections` | POOL-28, POOL-89, POOL-91 to POOL-95, SNAP-25 to SNAP-27, BRW-30, FS-149, FS-150, TIME-01, TIME-03, TIME-05 to TIME-07, TIME-09, TIME-18 to TIME-21 | Shorter waits or a clock |
| C4 | **What ships**: images, compose files, Kubernetes | CI steps: start the arm64 images under emulation, run real work on the `runtime` image, pull a published image back, run `deployments/compose.yaml` and `example.yaml` as written; `TestK8sPodDeleted`, `TestK8sTwoPodsOneVolume`, `TestK8sDriverRestarted`, `TestK8sNodeRebooted`, `TestK8sTokenReplacedUnderAPod`, `TestK8sExampleAsWritten` | IMG-02, IMG-03, IMG-08 to IMG-13, K8S-06 to K8S-09, K8S-14, K8S-16, K8S-17, K8S-19, CI-02, CI-05 to CI-09, CI-11, CI-12 | Nothing new |
| C5 | **SMB and NFS, the finer behaviour** | `TestSharesSMBCachingSwitch`, `TestSharesSMBChangeNotifications`, `TestSharesNFS4Root`, `TestSharesNFSAttributes`, `TestSharesNFSACLs`, `TestSharesNFSDelegationClientGone` | SMB-54, SMB-56, SMB-60, NFS-05, NFS-43, NFS-44, NFS-60, NFS-62 to NFS-64 | The SMB client with leases and notifications |

### Stage D: the web app in a browser

A new `browser` suite: 81 scenarios proposed for the 222 journeys. The first
fifteen, where only a browser can find the bug
([09](coverage/09-web-app.md), section 9.26):

1. Every page of the built app from a real tritond with no console or
   content-security error; deep links, Back, reload.
2. First setup on a fresh node, the recovery key downloaded and compared.
3. Sign in, stay in across a reload, sign out.
4. Add a Drive and a OneDrive account by clicking through cloudsim's Google
   and Microsoft and back.
5. Uploads from a real file input, a picked folder, a dropped folder.
6. A 40 MiB upload through a dropped connection; a reload mid-upload.
7. Downloads: a non-Latin file name, a folder as a zip.
8. Previews: a picture, a PDF, a video seek, the first megabyte of text.
9. The public link page with no session: password, folder, downloads.
10. The file browser with names a browser can mangle, and a rename.
11. The locked page: a sign-in unlocks, a recovery key unlocks, Tang moves an
    open tab on.
12. The node locks, or the session ends, under an open page.
13. Take, browse and restore from a snapshot.
14. A non-administrator: their menu, an administrator's address typed by
    hand, their share's files.
15. The second step added at sign-in from the QR code.

### Where the new scenarios would run

| Suite | New | Suggested cadence |
| --- | --- | --- |
| smoke | 167 new, 17 to extend | Every push. It will need splitting to stay a few minutes: by area, run side by side |
| `files` (new: `TestFiles…`, `TestAcross…`) | 88 | Every push: small files, correctness only. Takes over `TestBrowseAcrossFrom*` |
| `shares` (new: `TestShares…`) | 50 | Every push or weekly |
| losses, pool, recovery, k8s | 61, 30, 84, 12 | Weekly, or before a release (Stage 0.6) |
| `oidc`, `upgrade`, `clock`, `soak` (new) | 14, 1, 1, 3 | `upgrade` before every release; the others weekly; `soak` by hand |
| `browser` (new) | 81 | Every push for the first fifteen |
| in process | 20 | With the Go tests |

## Found on the way

Things in the product, the bench or the documents that reading turned up.
The first five were checked by hand; the rest are as the study reported them
and deserve a look.

- A skipped bench scenario is reported as passed (finding 2).
- The speed suite, and with it the cross-protocol checks, runs in no
  workflow (finding 1).
- The web app asks `/api/state` once, on load (`web/src/App.tsx`). Nothing
  handles a 401, or a 503 `node_locked`, that arrives later: a session that
  ends, or a node that locks, under an open page shows errors until a reload
  (WEB-22, WEB-23).
- The grace before deletes cannot be shortened (finding 14), so no bench can
  see space come back.
- PLAN.md says NFS is mounted "with and without `nolock`"; the runner mounts
  NFS 3 with `nolock` only (`runner/clients.go`), and the client container
  runs no `rpc.statd`.
- `configs/tritond.env.example` lacks seven variables the daemon reads:
  `TD_WRITE_LOG`, `TD_NFS_LOCKS`, `TD_NFS_DELEGATIONS`, `TD_S3_LISTEN`,
  `TD_S3_PUBLIC_URL`, `TD_S3_REGION`, `TD_S3_DOMAIN`. The NFSv3 fork reads
  `LOG_LEVEL`, which no document names.
- `make test-integration` tests nothing: `test/integration/` is empty and no
  file has the `integration` tag. PLAN.md lists `make e2e-full` and
  `make e2e-soak`; the Makefile has neither.
- The S3 gateway's hourly sweep removes every upload-area entry a day old by
  modified time; the web app's paused uploads live in the same area, kept by
  idle time. No test has both (S3-54).
- Nothing was found that stops two daemons on one data directory (OPS-36).
- No handler was found for MOUNT's EXPORT call, which `showmount -e` sends.
- `DELETE /api/me/files/{share}/uploads/{id}` is called by no test at any
  tier; the four `/api/disks` routes have no `httpapi` test.
- `deployments/compose.yaml` sets no `stop_grace_period`: Docker gives a stop
  ten seconds, and a stop with data waiting has no test (OPS-20).
- The `csi` image is neither built on a push nor published; the Kubernetes
  manifest names `tritondrive-csi:local`.
- `layer3.md`'s and `test/README.md`'s test matrices lag: several tests named
  in 02 are in neither.
- Promised and tested nowhere, because no tier can run them: Windows' and
  macOS's own clients (Explorer, Finder, Previous Versions, the Security tab).

Each detail file ends with "What the docs say and tests don't": the full
lists are there.

## How far to trust this

- **Nothing was run.** Every status comes from reading scenarios, runner code
  and tests. A scenario may check more or less than its code reads as
  checking.
- **Bench cells** cite the file and line where the check was read. **Below
  the bench**, many tests were matched by name and doc comment, not line by
  line. 85 rows carry "(unverified)".
- **"None" means none found.** A test in a package the area's reader did not
  search could exist.
- **In about a dozen rows what TritonDrive does is not known** (a share whose
  folder is renamed, a link whose file is replaced, an import under other
  account names, a missing `keyslots.json`, an old backup started on a pool
  that moved on). Their scenarios say "record which": write them to find out,
  then decide what is right.
- **The proposed names are proposals.** Many close one gap each; scenarios
  that share a setup should be written as one.
- **Not known**: whether GitHub's runners have the `nfs` and `nvme-tcp`
  modules, which decides whether the kernel NFS tests and the disk scenarios
  run in CI at all.
- The checkout had uncommitted changes (the FUSE mount, `sqlitedb`, the
  workflows, the runner's clients); they were read as they were.
