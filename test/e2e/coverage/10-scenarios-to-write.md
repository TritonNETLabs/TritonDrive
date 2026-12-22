# 10. Scenarios to write

Part of the [end-to-end coverage plan](../COVERAGE.md). Every scenario the detail tables (01 to 09) propose, by the suite it belongs to, with the gaps it closes. An ID leads to its row: the row says what the scenario does and checks, and what the bench lacks for it. Gaps whose proposal is an addition described in words, a CI step, or "the same scenario with another client" are in the detail tables only. The plan's order of work is in [COVERAGE.md](../COVERAGE.md): this file is the full list behind it, made by script from the tables.

| Suite | New scenarios | Gaps they close |
| --- | --- | --- |
| Smoke suite (every push) | 167 | 275 |
| A new `files` suite | 88 | 95 |
| A new `shares` suite | 50 | 75 |
| Losses suite (weekly) | 62 | 63 |
| Pool suite (weekly) | 30 | 31 |
| Recovery suite (weekly) | 84 | 119 |
| Kubernetes suite (weekly) | 12 | 12 |
| A new `oidc` suite | 14 | 16 |
| A new `upgrade` suite | 1 | 5 |
| A new `clock` suite | 1 | 1 |
| A new `soak` suite | 3 | 4 |
| Speed suite (by hand) | 3 | 3 |
| A new `browser` suite | 81 | 217 |
| In-process tests | 20 | 22 |
| Existing scenarios to extend | 30 | 117 |

## 10.1 Existing scenarios to extend

Cheapest first: these run already, so each addition is a few lines in a scenario that has its bench set up.

| Scenario | Gaps the additions close |
| --- | --- |
| `TestRecoveryFromTheClouds` | ALERT-35, AUDIT-19, BRW-32, FS-71, FS-80, FS-101, KEY-13, LINK-23, LINK-24, PERM-13, POOL-114, POOL-122, SEC-19, SEC-59, SFTP-31, SNAP-36, SNAP-37, USR-22 |
| `TestRecoveryLevels` | ALERT-34, ALERT-36, AUDIT-15, LINK-22, NFS-74, NFS-75, OBS-11, OBS-25, OPS-10, SEC-30, SEC-35, SEC-36, SEC-43, SEC-46, SEC-48, SEC-62, SMB-64 |
| `TestRecoveryPrivateVolumeAfterARestart` | BRW-55, LINK-21, NFS-69, S3-19, SEC-05, SFTP-27, SMB-63, SNAP-38, VOL-09 |
| `TestSmokePublicLinks` | LINK-09, LINK-11, LINK-12, LINK-17, LINK-18, LINK-25, LINK-26, LINK-27 |
| `TestSmokeAuditLog` | AUDIT-05, AUDIT-07, AUDIT-09, AUDIT-11, AUDIT-20, PERM-14, SNAP-40 |
| `TestSmokeWebAppUserRules` | BRW-61, BRW-63, PERM-10, SEC-13, SNAP-39, USR-15, USR-16 |
| `TestLossKilledMidUpload` | DAV-38, FS-114, NFS-51, NFS-56, S3-42, SFTP-28 |
| `TestSmokeSignInBlocksAnAddress` | ALERT-31, AUDIT-13, AUTH-54, AUTH-63, OBS-16, SFTP-06 |
| `TestSmokeVolumeRenamed` | LINK-28, NFS-61, NVME-11, VOL-18, VOL-21 |
| `TestSmokeCopiesShareBlocks` | BRW-44, DAV-12, S3-35 |
| `TestSmokeSignInSessions` | AUTH-06, AUTH-10, AUTH-19 |
| `TestSmokeUploadResumed` | BRW-12, BRW-14, BRW-15 |
| `TestLossBeyondTolerance` | ALERT-21, POOL-51 |
| `TestRecoveryTangAfterARestart` | SEC-21, SEC-27 |
| `TestSmokeSecondStepAppPasswords` | AUTH-87, AUTH-88 |
| `TestSmokeSecondStepSignIn` | AUTH-71, AUTH-72 |
| `TestSmokeSignInProtectsAnAccount` | AUTH-60, OBS-16 |
| `TestSmokeThumbnails` | BRW-53, BRW-54 |
| `TestSmokeTrashAndRestore` | BRW-27, BRW-66 |
| `TestSmokeZipDownload` | BRW-20, BRW-68 |
| `TestK8sPodThroughARestart` | K8S-14 |
| `TestLossAccountFull` | POOL-45 |
| `TestLossAccountWiped` | POOL-31 |
| `TestLossOneDriveSignInRevoked` | ACC-28 |
| `TestPoolProtectionChangeThenAnAccountWiped` | VOL-16 |
| `TestRecoveryServiceAccountAfterARestart` | USR-26 |
| `TestRecoveryVolumeMadePrivateAfterARestart` | VOL-23 |
| `TestSmokeCopyToVolume` | BRW-50 |
| `TestSmokeDiskOneMachineAtATime` | VOL-26 |
| `TestSmokeSecondStepRequired` | AUTH-78 |

## 10.2 Smoke suite (every push)

New scenarios for the suite that gates every release.

| Scenario | Closes | Detail |
| --- | --- | --- |
| `TestSmokeWebDAVEveryMethod` | DAV-05, DAV-06, DAV-07, DAV-09, DAV-10, DAV-13, DAV-14, DAV-21 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokePermissionsEnforced` | BRW-45, PERM-03, PERM-04, PERM-05, PERM-06, PERM-07, PERM-15 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeS3Objects` | S3-18, S3-24, S3-25, S3-26, S3-27, S3-28, S3-29 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeSnapshotBrowse` | SNAP-01, SNAP-02, SNAP-03, SNAP-04, SNAP-05, SNAP-06, SNAP-07 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeSFTPFileOperations` | SFTP-10, SFTP-11, SFTP-12, SFTP-13, SFTP-14, SFTP-18 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeVolumeQuota` | BRW-31, BRW-44, BRW-49, SNAP-21, SNAP-29, VOL-04 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeAlertDestinations` | ALERT-05, ALERT-06, ALERT-07, ALERT-08, ALERT-09 | [06](06-sign-in-users-security.md) |
| `TestSmokeDeleteAUser` | USR-08, USR-09, USR-10, USR-11, USR-13 | [06](06-sign-in-users-security.md) |
| `TestSmokeS3Keys` | S3-02, S3-03, S3-04, S3-05, S3-06 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeShareOptions` | SHR-02, SHR-03, SHR-04, SHR-12, SHR-15 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeGroups` | PERM-11, PERM-12, USR-20, USR-21 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeMetricsFollowTheWork` | OBS-06, OBS-10, OBS-13, OBS-15 | [08](08-daemon-operations.md) |
| `TestSmokeReadOnlyShare` | DAV-22, S3-12, SFTP-20, SHR-05 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeS3Multipart` | S3-44, S3-45, S3-48, S3-53 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeSnapshotRestore` | SNAP-16, SNAP-17, SNAP-18, SNAP-22 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeBrowserRefusals` | BRW-09, BRW-22, BRW-34 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeLocksAcrossProtocols` | DAV-19, S3-39, SFTP-25 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokePermissionsDialog` | PERM-01, PERM-02, PERM-08 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokePublicLinkFollows` | LINK-13, LINK-14, LINK-15 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeQuotaOverEveryProtocol` | DAV-35, S3-37, SFTP-19 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeRoleChange` | USR-04, USR-05, USR-06 | [06](06-sign-in-users-security.md) |
| `TestSmokeS3Buckets` | S3-08, S3-09, S3-10 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeS3MultipartRefused` | S3-46, S3-47, S3-52 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeSFTPLinks` | SFTP-15, SFTP-16, SFTP-17 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeShareAccessChanged` | BRW-71, SHR-06, SHR-07 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeSnapshotLocked` | SNAP-13, SNAP-14, VOL-27 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeWebDAVLockReleased` | DAV-17, DAV-18, DAV-20 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeBrowserLinks` | BRW-36, BRW-37 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeBrowserMove` | BRW-23, BRW-24 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeDiskDiscovery` | NVME-18, NVME-24 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeDiskRules` | NVME-02, NVME-09 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeLoginLink` | OPS-07, OPS-08 | [08](08-daemon-operations.md) |
| `TestSmokeMyShares` | SHR-17, SHR-18 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeNFSFileOperations` | NFS-25, NFS-26 | [01](01-smb-nfs.md) |
| `TestSmokeNoSecretsReturned` | SEC-63, SEC-64 | [06](06-sign-in-users-security.md) |
| `TestSmokeS3Deletes` | S3-32, S3-33 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeS3Listing` | S3-30, S3-31 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeS3Unsupported` | S3-13, S3-36 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeSFTPAccessTakenAwayMidSession` | SFTP-22, SFTP-23 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeSecondStepOffAndCodes` | AUTH-73, AUTH-74 | [06](06-sign-in-users-security.md) |
| `TestSmokeSessionCookie` | AUTH-08, AUTH-22 | [06](06-sign-in-users-security.md) |
| `TestSmokeShareConfined` | DAV-23, SFTP-21 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeSnapshotDeleted` | SNAP-10, SNAP-12 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeSnapshotRestoreVolume` | SNAP-19, SNAP-20 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeSnapshotSchedule` | SNAP-24, SNAP-25 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeSnapshotsWebDAVAndSFTP` | SNAP-30, SNAP-34 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeAccountAddRefusals` | ACC-11 | [05](05-pool-accounts-encryption.md) |
| `TestSmokeAccountKeepsItsNameAndStorage` | ACC-14 | [05](05-pool-accounts-encryption.md) |
| `TestSmokeAccountSpeedTest` | ACC-38 | [05](05-pool-accounts-encryption.md) |
| `TestSmokeAccountTestedBeforeAdding` | ACC-10 | [05](05-pool-accounts-encryption.md) |
| `TestSmokeAcrossFromS3` | S3-38 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeAcrossFromSFTPOpenSSH` | SFTP-30 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeAcrossFromWebDAVCurl` | DAV-36 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeAdminSetsAPassword` | USR-03 | [06](06-sign-in-users-security.md) |
| `TestSmokeAuditEveryArea` | AUDIT-12 | [06](06-sign-in-users-security.md) |
| `TestSmokeBehindAProxy` | OPS-48 | [08](08-daemon-operations.md) |
| `TestSmokeBrowserFileInUse` | BRW-33 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeBrowserListing` | BRW-03 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeBrowserOddNames` | BRW-05 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeBrowserPreview` | BRW-18 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeBrowserRanges` | BRW-17 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeCSRFHeader` | AUTH-20 | [06](06-sign-in-users-security.md) |
| `TestSmokeColdRead` | FS-143 | [03](03-files-across-protocols.md) |
| `TestSmokeCopyCancelled` | BRW-47 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeDailyDownloadLimit` | POOL-81 | [05](05-pool-accounts-encryption.md) |
| `TestSmokeDailyLimitEndsAtMidnight` | POOL-78 | [05](05-pool-accounts-encryption.md) |
| `TestSmokeDiskAndSnapshots` | NVME-23 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeDiskDeleted` | NVME-10 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeDiskFioVerify` | NVME-21 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeDiskHidden` | NVME-22 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeDiskMachineNotListed` | NVME-03 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeDiskSameMachineAgain` | NVME-08 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeDiskSilentMachineLetGo` | NVME-20 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeDiskTrim` | NVME-19 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeDiskVolumeFull` | NVME-28 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeDriveTokensRenewed` | ACC-36 | [05](05-pool-accounts-encryption.md) |
| `TestSmokeDriveWithoutASizeStaysOut` | ACC-06 | [05](05-pool-accounts-encryption.md) |
| `TestSmokeEmptyTrash` | BRW-29 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeEveryAccountHoldsThePoolsRecords` | POOL-127 | [05](05-pool-accounts-encryption.md) |
| `TestSmokeForwardedForIgnored` | OPS-47 | [08](08-daemon-operations.md) |
| `TestSmokeGoogleClientSettings` | ACC-32 | [05](05-pool-accounts-encryption.md) |
| `TestSmokeGoogleSignInRefusals` | ACC-07 | [05](05-pool-accounts-encryption.md) |
| `TestSmokeLargeFileWebDAVCurl` | DAV-41 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeLinksOverWebDAV` | DAV-34 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeLoginLinkPastSecondStep` | OPS-09 | [08](08-daemon-operations.md) |
| `TestSmokeManyClients` | FS-134 | [03](03-files-across-protocols.md) |
| `TestSmokeManySmallFiles` | FS-18 | [03](03-files-across-protocols.md) |
| `TestSmokeMetricsNeedTheToken` | OBS-03 | [08](08-daemon-operations.md) |
| `TestSmokeMetricsToken` | SEC-70 | [06](06-sign-in-users-security.md) |
| `TestSmokeMicrosoftAppSettings` | ACC-33 | [05](05-pool-accounts-encryption.md) |
| `TestSmokeMicrosoftSignInRefusals` | ACC-08 | [05](05-pool-accounts-encryption.md) |
| `TestSmokeNFSActsAsUser` | SHR-11 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeNFSNetworks` | SHR-10 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeNFSv3Locks` | IMG-15 | [08](08-daemon-operations.md) |
| `TestSmokeNoPlaintextInTheClouds` | POOL-123 | [05](05-pool-accounts-encryption.md) |
| `TestSmokeNoSecretInAnyAnswer` | ACC-23 | [05](05-pool-accounts-encryption.md) |
| `TestSmokeNoSecretOnTheNodesDisk` | ACC-24 | [05](05-pool-accounts-encryption.md) |
| `TestSmokeNoSecretsInLogs` | SEC-65 | [06](06-sign-in-users-security.md) |
| `TestSmokeNothingIsCompressed` | FS-148 | [03](03-files-across-protocols.md) |
| `TestSmokeOwnS3Key` | SHR-20 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeOwnSMBPassword` | SHR-19 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeOwnersFilesLeftAlone` | POOL-125 | [05](05-pool-accounts-encryption.md) |
| `TestSmokePerformance` | OBS-19 | [08](08-daemon-operations.md) |
| `TestSmokePermissionsAcrossProtocols` | PERM-09 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokePrivateVolumeNeedsAHolder` | SEC-17 | [06](06-sign-in-users-security.md) |
| `TestSmokeProvidersOffered` | ACC-13 | [05](05-pool-accounts-encryption.md) |
| `TestSmokePublicLinkGuessing` | LINK-19 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokePublicLinkMakerLosesAccess` | LINK-16 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeS3AccountWithPrefix` | ACC-02 | [05](05-pool-accounts-encryption.md) |
| `TestSmokeS3Mc` | S3-23 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeS3OverTLS` | S3-16 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeS3Presigned` | S3-17 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeS3Refused` | S3-11 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeS3S5cmd` | S3-23 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeS3UploadsSwept` | S3-49 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeS3VirtualHost` | S3-15 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeSFTPOnlySFTP` | SFTP-08 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeSFTPRclone` | SFTP-02 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeSFTPScp` | SFTP-03 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeSFTPTopDirectory` | SFTP-09 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeSMBFileOperations` | SMB-28 | [01](01-smb-nfs.md) |
| `TestSmokeSameCloudAccountTwice` | ACC-09 | [05](05-pool-accounts-encryption.md) |
| `TestSmokeSameStorageTwice` | ACC-12 | [05](05-pool-accounts-encryption.md) |
| `TestSmokeSecondStepGuessing` | AUTH-59 | [06](06-sign-in-users-security.md) |
| `TestSmokeSecurityHeaders` | SEC-69 | [06](06-sign-in-users-security.md) |
| `TestSmokeServiceAccountRules` | USR-25 | [06](06-sign-in-users-security.md) |
| `TestSmokeSetupOnce` | AUTH-02 | [06](06-sign-in-users-security.md) |
| `TestSmokeShardsOnDifferentAccounts` | POOL-126 | [05](05-pool-accounts-encryption.md) |
| `TestSmokeShareAccessAtOnce` | DAV-24 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeShareDeleted` | SHR-08 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeShareFolderGone` | SHR-23 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeSharePassword` | SHR-21 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeSharePasswordForSSOUser` | DAV-32 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeSignInBlockLeavesSMBAndS3` | AUTH-61 | [06](06-sign-in-users-security.md) |
| `TestSmokeSignInCountsEveryPassword` | AUTH-57 | [06](06-sign-in-users-security.md) |
| `TestSmokeSignInOldPasswordRetried` | AUTH-53 | [06](06-sign-in-users-security.md) |
| `TestSmokeSignInTiming` | AUTH-23 | [06](06-sign-in-users-security.md) |
| `TestSmokeSignInUntrustedProxy` | AUTH-62 | [06](06-sign-in-users-security.md) |
| `TestSmokeSmallFilesGoUpInPacks` | POOL-128 | [05](05-pool-accounts-encryption.md) |
| `TestSmokeSnapshotLockRunsOut` | SNAP-15 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeSnapshotPermissions` | SNAP-08 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeSnapshotRestoreInUse` | SNAP-23 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeSnapshotSchedulePrunes` | SNAP-26 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeSnapshotWhileWriting` | SNAP-09 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeSnapshotsFolderS3` | S3-40 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeSnapshotsFolderSFTP` | SFTP-24 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeSnapshotsFolderWebDAV` | DAV-33 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeSnapshotsNFS` | SNAP-31 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeSnapshotsS3` | SNAP-33 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeSnapshotsSMBPreviousVersions` | SNAP-32 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeSpeedTest` | OBS-20 | [08](08-daemon-operations.md) |
| `TestSmokeTrafficAcrossMidnight` | ACC-43 | [05](05-pool-accounts-encryption.md) |
| `TestSmokeTrashSwept` | BRW-30 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeTwoSharesOneVolume` | SHR-09 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeUserDeleted` | SHR-22 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeUserRefusedAdminRoutes` | AUTH-21 | [06](06-sign-in-users-security.md) |
| `TestSmokeUsersRefused` | USR-02 | [06](06-sign-in-users-security.md) |
| `TestSmokeVolumeDeleted` | VOL-24 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeVolumeNearlyFullAlert` | ALERT-26 | [06](06-sign-in-users-security.md) |
| `TestSmokeVolumeOfEachProfile` | VOL-01 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeVolumeRefusals` | VOL-02 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeVolumeUsage` | VOL-06 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeWebAppUserConfined` | BRW-64 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestSmokeWebDAVAsWindowsAndFinder` | DAV-43 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeWebDAVDavfs2` | DAV-02 | [02](02-webdav-sftp-s3-disks.md) |
| `TestSmokeWebDAVLockRunsOut` | TIME-15 | [08](08-daemon-operations.md) |
| `TestSmokeWebDAVRclone` | DAV-03 | [02](02-webdav-sftp-s3-disks.md) |

## 10.3 A new `files` suite

Everyday operations, names, links, attributes, ACLs, locks and concurrency across protocols (`TestFiles…`, `TestAcross…`). Correctness only, small files: fit to run on every push.

| Scenario | Closes | Detail |
| --- | --- | --- |
| `TestAcrossEveryPair` | FS-44, FS-45, FS-48, FS-49, FS-50 | [03](03-files-across-protocols.md) |
| `TestAcrossLockedVolume` | FS-156, FS-157 | [03](03-files-across-protocols.md) |
| `TestAcrossLocksSMB` | FS-102, FS-118 | [03](03-files-across-protocols.md) |
| `TestAcrossSeenWithin` | FS-55, FS-56 | [03](03-files-across-protocols.md) |
| `TestAcrossACLChangeWhileOpen` | FS-100 | [03](03-files-across-protocols.md) |
| `TestAcrossACLDeny` | FS-95 | [03](03-files-across-protocols.md) |
| `TestAcrossACLInheritance` | FS-93 | [03](03-files-across-protocols.md) |
| `TestAcrossACLRemovedAndUsersGone` | FS-98 | [03](03-files-across-protocols.md) |
| `TestAcrossACLRights` | FS-96 | [03](03-files-across-protocols.md) |
| `TestAcrossACLSetInTheWebApp` | FS-88 | [03](03-files-across-protocols.md) |
| `TestAcrossACLSetOverNFS4` | FS-92 | [03](03-files-across-protocols.md) |
| `TestAcrossACLSetOverSMB` | FS-91 | [03](03-files-across-protocols.md) |
| `TestAcrossDelegationRecall` | FS-117 | [03](03-files-across-protocols.md) |
| `TestAcrossDeleteSeen` | FS-59 | [03](03-files-across-protocols.md) |
| `TestAcrossDeleteWhileOpen` | FS-132 | [03](03-files-across-protocols.md) |
| `TestAcrossEmptyFolder` | FS-14 | [03](03-files-across-protocols.md) |
| `TestAcrossFreeSpaceAgrees` | FS-128 | [03](03-files-across-protocols.md) |
| `TestAcrossHardLinksOneFile` | FS-82 | [03](03-files-across-protocols.md) |
| `TestAcrossListingsAgree` | FS-19 | [03](03-files-across-protocols.md) |
| `TestAcrossLockAgainstLock` | FS-109 | [03](03-files-across-protocols.md) |
| `TestAcrossLockedNode` | FS-160 | [03](03-files-across-protocols.md) |
| `TestAcrossLocksGoWithTheirHolder` | FS-115 | [03](03-files-across-protocols.md) |
| `TestAcrossLocksListed` | FS-111 | [03](03-files-across-protocols.md) |
| `TestAcrossLocksNFS3` | FS-107 | [03](03-files-across-protocols.md) |
| `TestAcrossLocksNFS4` | FS-106 | [03](03-files-across-protocols.md) |
| `TestAcrossLocksOtherNames` | FS-116 | [03](03-files-across-protocols.md) |
| `TestAcrossLocksReleasedByAdmin` | FS-112 | [03](03-files-across-protocols.md) |
| `TestAcrossLocksThroughARestart` | FS-113 | [03](03-files-across-protocols.md) |
| `TestAcrossLocksWebDAV` | FS-105 | [03](03-files-across-protocols.md) |
| `TestAcrossLoggedWriteTime` | FS-54 | [03](03-files-across-protocols.md) |
| `TestAcrossLoggedWritesReadAtOnce` | FS-139 | [03](03-files-across-protocols.md) |
| `TestAcrossMacMetadata` | FS-79 | [03](03-files-across-protocols.md) |
| `TestAcrossNamesCase` | FS-33 | [03](03-files-across-protocols.md) |
| `TestAcrossNamesEscaped` | FS-32 | [03](03-files-across-protocols.md) |
| `TestAcrossNamesNormalization` | FS-28 | [03](03-files-across-protocols.md) |
| `TestAcrossNamesUnicode` | FS-27 | [03](03-files-across-protocols.md) |
| `TestAcrossNamesWindowsCannotShow` | FS-31 | [03](03-files-across-protocols.md) |
| `TestAcrossNoACLTwoUsers` | FS-85 | [03](03-files-across-protocols.md) |
| `TestAcrossOneFolderAtOnce` | FS-135 | [03](03-files-across-protocols.md) |
| `TestAcrossOwners` | FS-86 | [03](03-files-across-protocols.md) |
| `TestAcrossOwnership` | FS-97 | [03](03-files-across-protocols.md) |
| `TestAcrossRenameSeen` | FS-58 | [03](03-files-across-protocols.md) |
| `TestAcrossRenameWhileOpen` | FS-133 | [03](03-files-across-protocols.md) |
| `TestAcrossS3ETag` | FS-61 | [03](03-files-across-protocols.md) |
| `TestAcrossS3Folders` | FS-63 | [03](03-files-across-protocols.md) |
| `TestAcrossS3Metadata` | FS-62 | [03](03-files-across-protocols.md) |
| `TestAcrossSMBCachingOn` | FS-57 | [03](03-files-across-protocols.md) |
| `TestAcrossSMBNotify` | FS-60 | [03](03-files-across-protocols.md) |
| `TestAcrossSizesAgree` | FS-51 | [03](03-files-across-protocols.md) |
| `TestAcrossSymlinkDeleteKeepsTarget` | FS-68 | [03](03-files-across-protocols.md) |
| `TestAcrossSymlinkWriteThrough` | FS-69 | [03](03-files-across-protocols.md) |
| `TestAcrossSymlinksDangling` | FS-67 | [03](03-files-across-protocols.md) |
| `TestAcrossSymlinksFollowed` | FS-65 | [03](03-files-across-protocols.md) |
| `TestAcrossSymlinksStayInTheShare` | FS-66 | [03](03-files-across-protocols.md) |
| `TestAcrossTimesAgree` | FS-52 | [03](03-files-across-protocols.md) |
| `TestAcrossTimesMove` | FS-53 | [03](03-files-across-protocols.md) |
| `TestAcrossTwoWriters` | FS-129 | [03](03-files-across-protocols.md) |
| `TestAcrossTwoWritersApart` | FS-130 | [03](03-files-across-protocols.md) |
| `TestAcrossUnfinishedWrites` | FS-136 | [03](03-files-across-protocols.md) |
| `TestAcrossVolumeLockedMidWrite` | FS-158 | [03](03-files-across-protocols.md) |
| `TestAcrossWriteWhileReading` | FS-131 | [03](03-files-across-protocols.md) |
| `TestAcrossXattrs` | FS-73 | [03](03-files-across-protocols.md) |
| `TestAcrossXattrsFollowTheFile` | FS-80 | [03](03-files-across-protocols.md) |
| `TestFilesChmodWithACL` | FS-99 | [03](03-files-across-protocols.md) |
| `TestFilesDOSAttributesSMB` | FS-75 | [03](03-files-across-protocols.md) |
| `TestFilesDamagedCache` | FS-146 | [03](03-files-across-protocols.md) |
| `TestFilesDeepPath` | FS-30 | [03](03-files-across-protocols.md) |
| `TestFilesDeletedSpaceComesBack` | FS-149 | [03](03-files-across-protocols.md) |
| `TestFilesExclusiveCreate` | FS-21 | [03](03-files-across-protocols.md) |
| `TestFilesHardLinks` | FS-81 | [03](03-files-across-protocols.md) |
| `TestFilesHiddenAreas` | FS-37 | [03](03-files-across-protocols.md) |
| `TestFilesHiddenNamesRefused` | FS-41 | [03](03-files-across-protocols.md) |
| `TestFilesLoggedWritesAndChanges` | FS-141 | [03](03-files-across-protocols.md) |
| `TestFilesModes` | FS-22 | [03](03-files-across-protocols.md) |
| `TestFilesNFSActsAsItsUser` | FS-87 | [03](03-files-across-protocols.md) |
| `TestFilesNamesCaseSMB` | FS-34 | [03](03-files-across-protocols.md) |
| `TestFilesNamesRefused` | FS-36 | [03](03-files-across-protocols.md) |
| `TestFilesQuotaChanged` | FS-126 | [03](03-files-across-protocols.md) |
| `TestFilesQuotaHardLinksOnce` | FS-125 | [03](03-files-across-protocols.md) |
| `TestFilesQuotaLiveDataOnly` | FS-124 | [03](03-files-across-protocols.md) |
| `TestFilesReadCutShort` | FS-147 | [03](03-files-across-protocols.md) |
| `TestFilesRenameRefusals` | FS-10 | [03](03-files-across-protocols.md) |
| `TestFilesReservedAttributes` | FS-43 | [03](03-files-across-protocols.md) |
| `TestFilesStreamsSMB` | FS-77 | [03](03-files-across-protocols.md) |
| `TestFilesSymlinks` | FS-64 | [03](03-files-across-protocols.md) |
| `TestFilesSymlinksSMBClient` | FS-70 | [03](03-files-across-protocols.md) |
| `TestFilesXattrLimits` | FS-74 | [03](03-files-across-protocols.md) |
| `TestFilesXattrsNFS42` | FS-72 | [03](03-files-across-protocols.md) |

## 10.4 A new `shares` suite

SMB and NFS as their own clients see them (`TestShares…`).

| Scenario | Closes | Detail |
| --- | --- | --- |
| `TestSharesSMBAttributes` | SMB-38, SMB-39, SMB-40, SMB-41 | [01](01-smb-nfs.md) |
| `TestSharesSMBLocks` | SMB-49, SMB-50, SMB-51, SMB-52 | [01](01-smb-nfs.md) |
| `TestSharesSMBPreviousVersions` | SMB-43, SMB-44, SMB-45, SMB-46 | [01](01-smb-nfs.md) |
| `TestSharesSMBRefusals` | SMB-05, SMB-06, SMB-07, SMB-09 | [01](01-smb-nfs.md) |
| `TestSharesNFSLocks` | NFS-48, NFS-49, NFS-60 | [01](01-smb-nfs.md) |
| `TestSharesNFSQuota` | NFS-37, NFS-38, NFS-39 | [01](01-smb-nfs.md) |
| `TestSharesSMBCachingSwitch` | SMB-54, SMB-55, SMB-56 | [01](01-smb-nfs.md) |
| `TestSharesLockReleasedByAdministrator` | NFS-54, NFS-58 | [01](01-smb-nfs.md) |
| `TestSharesNFS3WithLocks` | NFS-04, NFS-55 | [01](01-smb-nfs.md) |
| `TestSharesNFSActsAsUser` | NFS-11, NFS-12 | [01](01-smb-nfs.md) |
| `TestSharesNFSMountsRefused` | NFS-06, NFS-07 | [01](01-smb-nfs.md) |
| `TestSharesNFSNetworks` | NFS-07, NFS-09 | [01](01-smb-nfs.md) |
| `TestSharesNFSPort111Taken` | NFS-15, NFS-16 | [01](01-smb-nfs.md) |
| `TestSharesProtocolsOff` | NFS-17, SMB-20 | [01](01-smb-nfs.md) |
| `TestSharesSMBShareList` | SMB-10, SMB-11 | [01](01-smb-nfs.md) |
| `TestSharesHiddenAreas` | SMB-36 | [01](01-smb-nfs.md) |
| `TestSharesNFS4Root` | NFS-05 | [01](01-smb-nfs.md) |
| `TestSharesNFSACLs` | NFS-44 | [01](01-smb-nfs.md) |
| `TestSharesNFSAcrossShares` | NFS-36 | [01](01-smb-nfs.md) |
| `TestSharesNFSAttributes` | NFS-43 | [01](01-smb-nfs.md) |
| `TestSharesNFSBadRequests` | NFS-40 | [01](01-smb-nfs.md) |
| `TestSharesNFSDelegationClientGone` | NFS-64 | [01](01-smb-nfs.md) |
| `TestSharesNFSForgedHandles` | NFS-35 | [01](01-smb-nfs.md) |
| `TestSharesNFSHandles` | NFS-34 | [01](01-smb-nfs.md) |
| `TestSharesNFSIdleFileStored` | NFS-28 | [01](01-smb-nfs.md) |
| `TestSharesNFSListingWhileChanging` | NFS-23 | [01](01-smb-nfs.md) |
| `TestSharesNFSNetworkRemoved` | NFS-08 | [01](01-smb-nfs.md) |
| `TestSharesNFSNetworkRules` | NFS-13 | [01](01-smb-nfs.md) |
| `TestSharesNFSPortMapper` | NFS-14 | [01](01-smb-nfs.md) |
| `TestSharesNFSReadOnly` | NFS-10 | [01](01-smb-nfs.md) |
| `TestSharesNFSShareReservations` | NFS-59 | [01](01-smb-nfs.md) |
| `TestSharesSMBACLs` | SMB-42 | [01](01-smb-nfs.md) |
| `TestSharesSMBAccessRevoked` | SMB-13 | [01](01-smb-nfs.md) |
| `TestSharesSMBAfterARestore` | SMB-47 | [01](01-smb-nfs.md) |
| `TestSharesSMBAlwaysEncrypted` | SMB-08 | [01](01-smb-nfs.md) |
| `TestSharesSMBChangeNotifications` | SMB-60 | [01](01-smb-nfs.md) |
| `TestSharesSMBNamesAndSIDs` | SMB-17 | [01](01-smb-nfs.md) |
| `TestSharesSMBNamesInAnotherCase` | SMB-34 | [01](01-smb-nfs.md) |
| `TestSharesSMBNamesSambaCannotServe` | SMB-16 | [01](01-smb-nfs.md) |
| `TestSharesSMBOddNames` | SMB-35 | [01](01-smb-nfs.md) |
| `TestSharesSMBOwnPassword` | SMB-04 | [01](01-smb-nfs.md) |
| `TestSharesSMBPasswordChanged` | SMB-14 | [01](01-smb-nfs.md) |
| `TestSharesSMBQuota` | SMB-31 | [01](01-smb-nfs.md) |
| `TestSharesSMBReadOnly` | SMB-48 | [01](01-smb-nfs.md) |
| `TestSharesSMBSafeSave` | SMB-29 | [01](01-smb-nfs.md) |
| `TestSharesSMBShareDeleted` | SMB-12 | [01](01-smb-nfs.md) |
| `TestSharesSMBStaysInItsFolder` | SMB-23 | [01](01-smb-nfs.md) |
| `TestSharesSMBTwoClientsOneFile` | SMB-59 | [01](01-smb-nfs.md) |
| `TestSharesSMBUserDeleted` | SMB-15 | [01](01-smb-nfs.md) |
| `TestSharesSnapshotsOverNFS` | NFS-46 | [01](01-smb-nfs.md) |

## 10.5 Losses suite (weekly)

| Scenario | Closes | Detail |
| --- | --- | --- |
| `TestLossEveryAccountDown` | POOL-99, POOL-100 | [05](05-pool-accounts-encryption.md) |
| `TestLossMicrosoftSecretAboutToExpire` | ACC-35, ALERT-19 | [05](05-pool-accounts-encryption.md) |
| `TestLossNFS3LockThroughAKill` | NFS-56, NFS-57 | [01](01-smb-nfs.md) |
| `TestLossNFSLockNeverReclaimed` | NFS-52, NFS-53 | [01](01-smb-nfs.md) |
| `TestLossAccountAnsweringErrors` | POOL-37 | [05](05-pool-accounts-encryption.md) |
| `TestLossAccountRefusingConnections` | POOL-37 | [05](05-pool-accounts-encryption.md) |
| `TestLossAccountUnreachableAlert` | ALERT-23 | [06](06-sign-in-users-security.md) |
| `TestLossAlertNotRepeatedAfterARestart` | ALERT-33 | [06](06-sign-in-users-security.md) |
| `TestLossAlertsForADownAndAFullAccount` | POOL-65 | [05](05-pool-accounts-encryption.md) |
| `TestLossAlertsUrgentOnly` | ALERT-10 | [06](06-sign-in-users-security.md) |
| `TestLossCacheCorrupted` | POOL-103 | [05](05-pool-accounts-encryption.md) |
| `TestLossCacheLostBeforeUpload` | POOL-102 | [05](05-pool-accounts-encryption.md) |
| `TestLossChecksRunOnTheirOwn` | POOL-94 | [05](05-pool-accounts-encryption.md) |
| `TestLossCorruptBeyondTolerance` | POOL-59 | [05](05-pool-accounts-encryption.md) |
| `TestLossCorruptedBytesOnEveryKind` | POOL-58 | [05](05-pool-accounts-encryption.md) |
| `TestLossDataDirectoryFull` | POOL-107 | [05](05-pool-accounts-encryption.md) |
| `TestLossDeepCheckThroughARestart` | POOL-64 | [05](05-pool-accounts-encryption.md) |
| `TestLossDiskBeyondTolerance` | NVME-26 | [02](02-webdav-sftp-s3-disks.md) |
| `TestLossDiskUnplugged` | POOL-38 | [05](05-pool-accounts-encryption.md) |
| `TestLossDiskWiped` | POOL-56 | [05](05-pool-accounts-encryption.md) |
| `TestLossDoubleParityTwoAccountsWiped` | POOL-09 | [05](05-pool-accounts-encryption.md) |
| `TestLossDriveAccountDownDuringUploads` | POOL-35 | [05](05-pool-accounts-encryption.md) |
| `TestLossFlakyAccounts` | POOL-39 | [05](05-pool-accounts-encryption.md) |
| `TestLossFoundAgain` | POOL-52 | [05](05-pool-accounts-encryption.md) |
| `TestLossKilledMidMultipart` | S3-51 | [02](02-webdav-sftp-s3-disks.md) |
| `TestLossKilledMidNFSWrite` | NFS-30 | [01](01-smb-nfs.md) |
| `TestLossKilledMidSMBWrite` | SMB-32 | [01](01-smb-nfs.md) |
| `TestLossKilledMidUploadLeavesNoGarbage` | POOL-92 | [05](05-pool-accounts-encryption.md) |
| `TestLossLessProtectedAlert` | ALERT-27 | [06](06-sign-in-users-security.md) |
| `TestLossLocalDiskFull` | OPS-34 | [08](08-daemon-operations.md) |
| `TestLossMaintenanceKeepsFailing` | ALERT-30 | [06](06-sign-in-users-security.md) |
| `TestLossNFSDelegationThroughAKill` | NFS-65 | [01](01-smb-nfs.md) |
| `TestLossOneDriveAccountDownDuringUploads` | POOL-36 | [05](05-pool-accounts-encryption.md) |
| `TestLossOneDriveAccountShrinks` | POOL-44 | [05](05-pool-accounts-encryption.md) |
| `TestLossOneDriveAccountWiped` | POOL-56 | [05](05-pool-accounts-encryption.md) |
| `TestLossOnlyASnapshotAffected` | POOL-53 | [05](05-pool-accounts-encryption.md) |
| `TestLossPackHalfLost` | POOL-129 | [05](05-pool-accounts-encryption.md) |
| `TestLossPlacementDatabaseGone` | OPS-31 | [08](08-daemon-operations.md) |
| `TestLossProviderRollsBackPoolRecords` | KEY-20 | [05](05-pool-accounts-encryption.md) |
| `TestLossReadThrottledThroughout` | POOL-42 | [05](05-pool-accounts-encryption.md) |
| `TestLossReadsRepairWhatTheyFind` | POOL-62 | [05](05-pool-accounts-encryption.md) |
| `TestLossRecordsNotSaved` | ALERT-22 | [06](06-sign-in-users-security.md) |
| `TestLossRefreshOfADownAccount` | ACC-19 | [05](05-pool-accounts-encryption.md) |
| `TestLossRepairCountsAsUpkeep` | ACC-42 | [05](05-pool-accounts-encryption.md) |
| `TestLossRepairWithNowhereToGo` | POOL-63 | [05](05-pool-accounts-encryption.md) |
| `TestLossRequestsPerMinuteLimit` | POOL-41 | [05](05-pool-accounts-encryption.md) |
| `TestLossRestartWithAnAccountDown` | POOL-22 | [05](05-pool-accounts-encryption.md) |
| `TestLossS3AccountWiped` | POOL-56 | [05](05-pool-accounts-encryption.md) |
| `TestLossS3CredentialsForAnotherBucket` | ACC-29 | [05](05-pool-accounts-encryption.md) |
| `TestLossS3KeyDeactivatedThenBack` | ACC-31 | [05](05-pool-accounts-encryption.md) |
| `TestLossS3KeyThatSeesNoPoolData` | ACC-30 | [05](05-pool-accounts-encryption.md) |
| `TestLossSMBLockThroughAKill` | SMB-53 | [01](01-smb-nfs.md) |
| `TestLossSambaRPCKilled` | SMB-18 | [01](01-smb-nfs.md) |
| `TestLossSmallFilesWaitWhileAccountsAreDown` | POOL-97 | [05](05-pool-accounts-encryption.md) |
| `TestLossSmbdKilled` | SMB-19 | [01](01-smb-nfs.md) |
| `TestLossSnapshotsCannotBeSaved` | POOL-90 | [05](05-pool-accounts-encryption.md) |
| `TestLossSpeedTestOfADownAccount` | ACC-39 | [05](05-pool-accounts-encryption.md) |
| `TestLossStoppedMidNFSWrite` | NFS-32 | [01](01-smb-nfs.md) |
| `TestLossSuperblocksDamaged` | POOL-23 | [05](05-pool-accounts-encryption.md) |
| `TestLossSwappedObjects` | KEY-19 | [05](05-pool-accounts-encryption.md) |
| `TestLossTripleMirrorTwoAccountsWiped` | POOL-08 | [05](05-pool-accounts-encryption.md) |
| `TestLossesSnapshotOutlivesItsFiles` | SNAP-11 | [04](04-volumes-shares-snapshots-browser.md) |

## 10.6 Pool suite (weekly)

| Scenario | Closes | Detail |
| --- | --- | --- |
| `TestPoolFull` | POOL-83, POOL-84 | [05](05-pool-accounts-encryption.md) |
| `TestPoolAccountAddedWhileWriting` | POOL-11 | [05](05-pool-accounts-encryption.md) |
| `TestPoolAccountRemovedLeavesItsCloudAlone` | ACC-21 | [05](05-pool-accounts-encryption.md) |
| `TestPoolAccountSizeLowered` | ACC-17 | [05](05-pool-accounts-encryption.md) |
| `TestPoolAutoRebalanceKeepsToAQuarter` | POOL-75 | [05](05-pool-accounts-encryption.md) |
| `TestPoolCreateRefusals` | POOL-02 | [05](05-pool-accounts-encryption.md) |
| `TestPoolDeletedFilesFreeTheClouds` | POOL-91 | [05](05-pool-accounts-encryption.md) |
| `TestPoolDrainAWipedAccount` | POOL-14 | [05](05-pool-accounts-encryption.md) |
| `TestPoolDrainRefusedBelowTheProfile` | POOL-15 | [05](05-pool-accounts-encryption.md) |
| `TestPoolDrainStopped` | POOL-17 | [05](05-pool-accounts-encryption.md) |
| `TestPoolDrainThroughARestart` | POOL-18 | [05](05-pool-accounts-encryption.md) |
| `TestPoolDrainWhileWriting` | POOL-13 | [05](05-pool-accounts-encryption.md) |
| `TestPoolDrainWithNoRoomElsewhere` | POOL-16 | [05](05-pool-accounts-encryption.md) |
| `TestPoolDriveMovedToUnlimited` | POOL-85 | [05](05-pool-accounts-encryption.md) |
| `TestPoolFillsUpToTheReserve` | POOL-82 | [05](05-pool-accounts-encryption.md) |
| `TestPoolMemberCannotBeDeleted` | ACC-22 | [05](05-pool-accounts-encryption.md) |
| `TestPoolNarrowPoolWithACappedAccount` | POOL-80 | [05](05-pool-accounts-encryption.md) |
| `TestPoolOldSnapshotsGo` | POOL-89 | [05](05-pool-accounts-encryption.md) |
| `TestPoolPacksCompacted` | POOL-93 | [05](05-pool-accounts-encryption.md) |
| `TestPoolProfilesFollowTheAccounts` | POOL-04 | [05](05-pool-accounts-encryption.md) |
| `TestPoolProtectionChangeCancelled` | VOL-15 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestPoolProtectionChangeFreesOldCopies` | POOL-28 | [05](05-pool-accounts-encryption.md) |
| `TestPoolProtectionChangeNeedsRoom` | VOL-14 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestPoolProtectionChangeToLess` | VOL-13 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestPoolProtectionChangeToParityAndBack` | POOL-29 | [05](05-pool-accounts-encryption.md) |
| `TestPoolRebalanceAfterTheOwnerFreesSpace` | POOL-69 | [05](05-pool-accounts-encryption.md) |
| `TestPoolRebalanceGoesOnNextDay` | POOL-71 | [05](05-pool-accounts-encryption.md) |
| `TestPoolRebalanceStopped` | POOL-72 | [05](05-pool-accounts-encryption.md) |
| `TestPoolRebalanceThroughARestart` | POOL-73 | [05](05-pool-accounts-encryption.md) |
| `TestPoolSeesAnAccountGrowByItself` | POOL-95 | [05](05-pool-accounts-encryption.md) |

## 10.7 Recovery suite (weekly)

| Scenario | Closes | Detail |
| --- | --- | --- |
| `TestRecoveryAdministratorLevel` | AUTH-86, SEC-37, SEC-38, SEC-52, SEC-60, USR-07 | [06](06-sign-in-users-security.md) |
| `TestRecoveryLoginLink` | AUDIT-14, AUTH-24, AUTH-25, AUTH-26, AUTH-27, AUTH-28 | [06](06-sign-in-users-security.md) |
| `TestRecoveryKeySlotsListed` | KEY-03, KEY-05, KEY-06 | [05](05-pool-accounts-encryption.md) |
| `TestRecoveryLockedNodeOverEveryProtocol` | SEC-49, SEC-50, SEC-51 | [06](06-sign-in-users-security.md) |
| `TestRecoveryLockedNodeOverSharesProtocols` | DAV-31, NVME-17, S3-19 | [02](02-webdav-sftp-s3-disks.md) |
| `TestRecoveryPrivateVolumeMemberLeaves` | SEC-15, SEC-16, USR-12 | [06](06-sign-in-users-security.md) |
| `TestRecoveryServiceTokenReplaced` | USR-32, USR-33, USR-34 | [06](06-sign-in-users-security.md) |
| `TestRecoveryStopUnderLoad` | OPS-16, OPS-17, OPS-20 | [08](08-daemon-operations.md) |
| `TestRecoveryUnlockWithARecoveryKey` | AUTH-58, SEC-33, SEC-34 | [06](06-sign-in-users-security.md) |
| `TestRecoveryAlertTriedAgain` | ALERT-32, ALERT-37 | [06](06-sign-in-users-security.md) |
| `TestRecoveryAppPasswordAndAPrivateVolume` | DAV-29, DAV-30 | [02](02-webdav-sftp-s3-disks.md) |
| `TestRecoveryAppPasswordOpensNothing` | AUTH-84, AUTH-85 | [06](06-sign-in-users-security.md) |
| `TestRecoveryDiskThroughARestart` | NVME-13, NVME-14 | [02](02-webdav-sftp-s3-disks.md) |
| `TestRecoveryLevelFromDockerSettings` | SEC-54, SEC-55 | [06](06-sign-in-users-security.md) |
| `TestRecoveryRotationThroughAKill` | KEY-15, OPS-24 | [05](05-pool-accounts-encryption.md) |
| `TestRecoverySetupOnANewMachine` | AUTH-01, AUTH-03 | [06](06-sign-in-users-security.md) |
| `TestRecoveryTangImpostor` | ALERT-28, SEC-26 | [06](06-sign-in-users-security.md) |
| `TestRecoveryTangOptOut` | SEC-28, SEC-29 | [06](06-sign-in-users-security.md) |
| `TestRecoveryUsersUnlock` | SEC-39, USR-18 | [06](06-sign-in-users-security.md) |
| `TestRecoveryWithAPassphrase` | KEY-07, POOL-113 | [05](05-pool-accounts-encryption.md) |
| `TestRecoveryAccountsUnderOtherNames` | POOL-118 | [05](05-pool-accounts-encryption.md) |
| `TestRecoveryAfterACleanStop` | POOL-88 | [05](05-pool-accounts-encryption.md) |
| `TestRecoveryAlertByEmail` | ALERT-02 | [06](06-sign-in-users-security.md) |
| `TestRecoveryAlertByNtfy` | ALERT-03 | [06](06-sign-in-users-security.md) |
| `TestRecoveryAlertFormats` | ALERT-04 | [06](06-sign-in-users-security.md) |
| `TestRecoveryAuditAfterARestart` | AUDIT-18 | [06](06-sign-in-users-security.md) |
| `TestRecoveryAuditKeptAYear` | AUDIT-17 | [06](06-sign-in-users-security.md) |
| `TestRecoveryContainerReplaced` | UPG-13 | [08](08-daemon-operations.md) |
| `TestRecoveryCopyThroughARestart` | BRW-48 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestRecoveryCreateWithAccountsDown` | POOL-03 | [05](05-pool-accounts-encryption.md) |
| `TestRecoveryDailyCountsThroughAKill` | TIME-08 | [08](08-daemon-operations.md) |
| `TestRecoveryDataDirectoryRestored` | UPG-16 | [08](08-daemon-operations.md) |
| `TestRecoveryDatabasesLostKeysKept` | POOL-116 | [05](05-pool-accounts-encryption.md) |
| `TestRecoveryDiskKilledMidWrite` | NVME-15 | [02](02-webdav-sftp-s3-disks.md) |
| `TestRecoveryDiskReadCold` | NVME-26 | [02](02-webdav-sftp-s3-disks.md) |
| `TestRecoveryDiskWriteCacheOff` | NVME-27 | [02](02-webdav-sftp-s3-disks.md) |
| `TestRecoveryFromTheCloudsAfterAStop` | OPS-19 | [08](08-daemon-operations.md) |
| `TestRecoveryKeyAddedWhileAccountsAreDown` | KEY-10 | [05](05-pool-accounts-encryption.md) |
| `TestRecoveryKeyFileLost` | OPS-26 | [08](08-daemon-operations.md) |
| `TestRecoveryKeyOnlyLevel` | SEC-41 | [06](06-sign-in-users-security.md) |
| `TestRecoveryKeySlotRemoved` | KEY-08 | [05](05-pool-accounts-encryption.md) |
| `TestRecoveryKeySlotsFileDamaged` | KEY-21 | [05](05-pool-accounts-encryption.md) |
| `TestRecoveryLevelFromDocker` | IMG-13 | [08](08-daemon-operations.md) |
| `TestRecoveryLevelTampered` | SEC-57 | [06](06-sign-in-users-security.md) |
| `TestRecoveryLockedStill` | ALERT-14 | [06](06-sign-in-users-security.md) |
| `TestRecoveryLostKeyFile` | SEC-56 | [06](06-sign-in-users-security.md) |
| `TestRecoveryMachineLostMidRotation` | KEY-16 | [05](05-pool-accounts-encryption.md) |
| `TestRecoveryNoSecretsOnDisk` | SEC-66 | [06](06-sign-in-users-security.md) |
| `TestRecoveryOldBackupRestored` | UPG-17 | [08](08-daemon-operations.md) |
| `TestRecoveryOldKeyslotsOpenNothing` | KEY-18 | [05](05-pool-accounts-encryption.md) |
| `TestRecoveryPlacementRecordsLost` | POOL-24 | [05](05-pool-accounts-encryption.md) |
| `TestRecoveryPrivateShareMemberRemoved` | SHR-24 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestRecoveryPrivateVolumeNewMember` | SEC-14 | [06](06-sign-in-users-security.md) |
| `TestRecoveryPrivateVolumeOpenedOnTheWeb` | SEC-08 | [06](06-sign-in-users-security.md) |
| `TestRecoveryPrivateVolumeOpenedOverSFTP` | SEC-07 | [06](06-sign-in-users-security.md) |
| `TestRecoveryPrivateVolumeRenamed` | VOL-19 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestRecoveryPrivateVolumeWithARecoveryKey` | SEC-11 | [06](06-sign-in-users-security.md) |
| `TestRecoveryPublicLinksAfterARestart` | LINK-20 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestRecoveryRemovedKeyOpensNothing` | KEY-09 | [05](05-pool-accounts-encryption.md) |
| `TestRecoveryRotationThenARestart` | KEY-12 | [05](05-pool-accounts-encryption.md) |
| `TestRecoveryRotationWhileWriting` | KEY-14 | [05](05-pool-accounts-encryption.md) |
| `TestRecoveryRotationWithAccountsDown` | KEY-17 | [05](05-pool-accounts-encryption.md) |
| `TestRecoveryS3MultipartThroughARestart` | S3-50 | [02](02-webdav-sftp-s3-disks.md) |
| `TestRecoverySFTPHostKeyThroughARestart` | SFTP-07 | [02](02-webdav-sftp-s3-disks.md) |
| `TestRecoverySFTPRestartMidTransfer` | SFTP-26 | [02](02-webdav-sftp-s3-disks.md) |
| `TestRecoverySecondStepRunsOut` | AUTH-70 | [06](06-sign-in-users-security.md) |
| `TestRecoverySessionRunsOut` | AUTH-12 | [06](06-sign-in-users-security.md) |
| `TestRecoverySessionsAfterARestart` | AUTH-14 | [06](06-sign-in-users-security.md) |
| `TestRecoverySetupAtAdministrator` | AUTH-04 | [06](06-sign-in-users-security.md) |
| `TestRecoverySignInBlockAfterARestart` | AUTH-56 | [06](06-sign-in-users-security.md) |
| `TestRecoverySignInBlockRunsOut` | AUTH-55 | [06](06-sign-in-users-security.md) |
| `TestRecoverySnapshotDamaged` | POOL-120 | [05](05-pool-accounts-encryption.md) |
| `TestRecoverySnapshotsAfterARestart` | SNAP-35 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestRecoverySnapshotsOnSchedule` | POOL-87 | [05](05-pool-accounts-encryption.md) |
| `TestRecoveryStartsWithTDKEK` | KEY-02 | [05](05-pool-accounts-encryption.md) |
| `TestRecoveryTamperedKeySlots` | POOL-115 | [05](05-pool-accounts-encryption.md) |
| `TestRecoveryTwoPoolsOnTheSameAccounts` | POOL-121 | [05](05-pool-accounts-encryption.md) |
| `TestRecoveryUnlockedWithoutThePool` | SEC-61 | [06](06-sign-in-users-security.md) |
| `TestRecoveryUploadThroughARestart` | BRW-16 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestRecoveryVolumeSettingsAfterARestart` | VOL-28 | [04](04-volumes-shares-snapshots-browser.md) |
| `TestRecoveryWebDAVLockThroughARestart` | DAV-16 | [02](02-webdav-sftp-s3-disks.md) |
| `TestRecoveryWithAnAccountGone` | POOL-117 | [05](05-pool-accounts-encryption.md) |
| `TestRecoveryWithoutASnapshot` | POOL-119 | [05](05-pool-accounts-encryption.md) |
| `TestRecoveryWriteLogDamaged` | OPS-35 | [08](08-daemon-operations.md) |

## 10.8 Kubernetes suite (weekly)

| Scenario | Closes | Detail |
| --- | --- | --- |
| `TestK8sDriverRestarted` | K8S-16 | [08](08-daemon-operations.md) |
| `TestK8sExampleAsWritten` | K8S-19 | [08](08-daemon-operations.md) |
| `TestK8sNodeRebooted` | K8S-17 | [08](08-daemon-operations.md) |
| `TestK8sNonRootPod` | K8S-20 | [08](08-daemon-operations.md) |
| `TestK8sOverHTTPS` | K8S-13 | [08](08-daemon-operations.md) |
| `TestK8sPodBeforeTritonDrive` | K8S-15 | [08](08-daemon-operations.md) |
| `TestK8sPodDeleted` | K8S-07 | [08](08-daemon-operations.md) |
| `TestK8sPodDeletedWhileDown` | K8S-08 | [08](08-daemon-operations.md) |
| `TestK8sReadOnlyVolume` | K8S-11 | [08](08-daemon-operations.md) |
| `TestK8sTokenReplacedUnderAPod` | K8S-06 | [08](08-daemon-operations.md) |
| `TestK8sTwoPodsOneVolume` | K8S-09 | [08](08-daemon-operations.md) |
| `TestK8sUnlocksALockedNode` | SEC-40 | [06](06-sign-in-users-security.md) |

## 10.9 A new `oidc` suite

Needs an OpenID Connect provider on the bench.

| Scenario | Closes | Detail |
| --- | --- | --- |
| `TestOIDCRoleFollowsTheGroup` | AUDIT-16, AUTH-31 | [06](06-sign-in-users-security.md) |
| `TestOIDCSignIn` | AUTH-29, AUTH-30 | [06](06-sign-in-users-security.md) |
| `TestOIDCAfterAnImport` | AUTH-41 | [06](06-sign-in-users-security.md) |
| `TestOIDCBadSettings` | AUTH-39 | [06](06-sign-in-users-security.md) |
| `TestOIDCCallbackRefusals` | AUTH-34 | [06](06-sign-in-users-security.md) |
| `TestOIDCFreshSignIn` | AUTH-37 | [06](06-sign-in-users-security.md) |
| `TestOIDCGroupsFromUserInfo` | AUTH-35 | [06](06-sign-in-users-security.md) |
| `TestOIDCNames` | AUTH-33 | [06](06-sign-in-users-security.md) |
| `TestOIDCPasswordsAreOff` | AUTH-32 | [06](06-sign-in-users-security.md) |
| `TestOIDCProviderDown` | AUTH-38 | [06](06-sign-in-users-security.md) |
| `TestOIDCSharePassword` | AUTH-36 | [06](06-sign-in-users-security.md) |
| `TestOIDCSignOut` | AUTH-42 | [06](06-sign-in-users-security.md) |
| `TestOIDCSwitchingEndsSessions` | AUTH-40 | [06](06-sign-in-users-security.md) |
| `TestOIDCUnlock` | AUTH-43 | [06](06-sign-in-users-security.md) |

## 10.10 A new `upgrade` suite

Needs the last release's image.

| Scenario | Closes | Detail |
| --- | --- | --- |
| `TestUpgradeFromLastRelease` | UPG-01, UPG-06, UPG-08, UPG-12, UPG-14 | [08](08-daemon-operations.md) |

## 10.11 A new `clock` suite

Needs a way to shorten or move the node's time.

| Scenario | Closes | Detail |
| --- | --- | --- |
| `TestClockSnapshotSchedule` | TIME-01 | [08](08-daemon-operations.md) |

## 10.12 A new `soak` suite

Hours long; by hand or nightly.

| Scenario | Closes | Detail |
| --- | --- | --- |
| `TestSoakMixedWork` | TIME-19, TIME-22 | [08](08-daemon-operations.md) |
| `TestSoakManyConnections` | TIME-21 | [08](08-daemon-operations.md) |
| `TestSoakSmallMachine` | TIME-20 | [08](08-daemon-operations.md) |

## 10.13 Speed suite (by hand)

| Scenario | Closes | Detail |
| --- | --- | --- |
| `TestSpeedFiguresMatchTheLine` | ACC-40 | [05](05-pool-accounts-encryption.md) |
| `TestAcrossRereadNFS41Kernel` | NFS-66 | [01](01-smb-nfs.md) |
| `TestSpeedSmallCache` | POOL-104 | [05](05-pool-accounts-encryption.md) |

## 10.14 A new `browser` suite

The built web app in a real browser against a real tritond.

| Scenario | Closes | Detail |
| --- | --- | --- |
| `TestBrowserSnapshots` | WEB-73, WEB-74, WEB-75, WEB-76, WEB-77, WEB-78, WEB-79, WEB-147, WEB-153 | [09](09-web-app.md) |
| `TestBrowserUser` | WEB-127, WEB-128, WEB-129, WEB-133, WEB-134, WEB-158, WEB-196, WEB-207, WEB-225 | [09](09-web-app.md) |
| `TestBrowserFilesEveryday` | WEB-100, WEB-101, WEB-102, WEB-103, WEB-104, WEB-116, WEB-124 | [09](09-web-app.md) |
| `TestBrowserPublicLinkVisitor` | WEB-161, WEB-162, WEB-163, WEB-164, WEB-165, WEB-166, WEB-167 | [09](09-web-app.md) |
| `TestBrowserOIDCSignIn` | WEB-13, WEB-14, WEB-89, WEB-135, WEB-183, WEB-187 | [09](09-web-app.md) |
| `TestBrowserPermissions` | WEB-125, WEB-148, WEB-149, WEB-150, WEB-151, WEB-152 | [09](09-web-app.md) |
| `TestBrowserPublicLinkMade` | WEB-85, WEB-154, WEB-155, WEB-156, WEB-157, WEB-168 | [09](09-web-app.md) |
| `TestBrowserPreview` | WEB-119, WEB-120, WEB-121, WEB-122, WEB-123 | [09](09-web-app.md) |
| `TestBrowserSecondStep` | WEB-10, WEB-11, WEB-93, WEB-201, WEB-204 | [09](09-web-app.md) |
| `TestBrowserTrash` | WEB-137, WEB-138, WEB-139, WEB-140, WEB-142 | [09](09-web-app.md) |
| `TestBrowserUserFiles` | WEB-130, WEB-131, WEB-132, WEB-136, WEB-141 | [09](09-web-app.md) |
| `TestBrowserUsers` | WEB-87, WEB-88, WEB-90, WEB-91, WEB-92 | [09](09-web-app.md) |
| `TestBrowserVolumes` | WEB-64, WEB-65, WEB-66, WEB-69, WEB-72, WEB-224 | [09](09-web-app.md) |
| `TestBrowserAddDriveAccount` | WEB-32, WEB-33, WEB-35, WEB-205 | [09](09-web-app.md) |
| `TestBrowserAlerts` | WEB-188, WEB-189, WEB-190, WEB-191 | [09](09-web-app.md) |
| `TestBrowserCopies` | WEB-143, WEB-144, WEB-145, WEB-146 | [09](09-web-app.md) |
| `TestBrowserDisks` | WEB-170, WEB-171, WEB-172, WEB-173 | [09](09-web-app.md) |
| `TestBrowserLockedPage` | WEB-17, WEB-19, WEB-20, WEB-21 | [09](09-web-app.md) |
| `TestBrowserPoolPage` | WEB-50, WEB-51, WEB-52, WEB-56 | [09](09-web-app.md) |
| `TestBrowserRebalance` | WEB-57, WEB-58, WEB-59, WEB-60 | [09](09-web-app.md) |
| `TestBrowserRecoveryKey` | WEB-178, WEB-179, WEB-180, WEB-181 | [09](09-web-app.md) |
| `TestBrowserShares` | WEB-80, WEB-82, WEB-83, WEB-84 | [09](09-web-app.md) |
| `TestBrowserTang` | WEB-71, WEB-184, WEB-185, WEB-186 | [09](09-web-app.md) |
| `TestBrowserAccountLimits` | WEB-36, WEB-37, WEB-61 | [09](09-web-app.md) |
| `TestBrowserAccountSignInAgain` | WEB-41, WEB-42, WEB-43 | [09](09-web-app.md) |
| `TestBrowserAccounts` | WEB-28, WEB-38, WEB-39 | [09](09-web-app.md) |
| `TestBrowserActivity` | WEB-192, WEB-193, WEB-194 | [09](09-web-app.md) |
| `TestBrowserEveryPage` | WEB-208, WEB-210, WEB-221 | [09](09-web-app.md) |
| `TestBrowserGettingStarted` | WEB-06, WEB-46, WEB-63 | [09](09-web-app.md) |
| `TestBrowserImportPool` | WEB-48, WEB-49, WEB-177 | [09](09-web-app.md) |
| `TestBrowserKeyboard` | WEB-215, WEB-216, WEB-217 | [09](09-web-app.md) |
| `TestBrowserPrivateVolume` | WEB-67, WEB-70, WEB-126 | [09](09-web-app.md) |
| `TestBrowserSecondStepRequired` | WEB-12, WEB-202, WEB-203 | [09](09-web-app.md) |
| `TestBrowserUploadResumed` | WEB-110, WEB-111, WEB-112 | [09](09-web-app.md) |
| `TestBrowserAddOneDriveAccount` | WEB-34, WEB-206 | [09](09-web-app.md) |
| `TestBrowserAddS3Account` | WEB-30, WEB-31 | [09](09-web-app.md) |
| `TestBrowserDownload` | WEB-113, WEB-114 | [09](09-web-app.md) |
| `TestBrowserFilesNavigate` | WEB-98, WEB-99 | [09](09-web-app.md) |
| `TestBrowserFirstSetup` | WEB-01, WEB-02 | [09](09-web-app.md) |
| `TestBrowserOverview` | WEB-25, WEB-26 | [09](09-web-app.md) |
| `TestBrowserPoolAccounts` | WEB-53, WEB-54 | [09](09-web-app.md) |
| `TestBrowserPublicLinksPage` | WEB-159, WEB-160 | [09](09-web-app.md) |
| `TestBrowserSecurityLevel` | WEB-174, WEB-175 | [09](09-web-app.md) |
| `TestBrowserServiceAccount` | WEB-95, WEB-96 | [09](09-web-app.md) |
| `TestBrowserSessionEndsUnderAnOpenPage` | WEB-23, WEB-94 | [09](09-web-app.md) |
| `TestBrowserSignInRefused` | WEB-09, WEB-198 | [09](09-web-app.md) |
| `TestBrowserSpeedTest` | WEB-45, WEB-62 | [09](09-web-app.md) |
| `TestBrowserThumbnails` | WEB-117, WEB-118 | [09](09-web-app.md) |
| `TestBrowserUpload` | WEB-105, WEB-106 | [09](09-web-app.md) |
| `TestBrowserUploadFolder` | WEB-107, WEB-108 | [09](09-web-app.md) |
| `TestBrowserAccountTraffic` | WEB-44 | [09](09-web-app.md) |
| `TestBrowserAccountTrouble` | WEB-40 | [09](09-web-app.md) |
| `TestBrowserAddFolderAccount` | WEB-29 | [09](09-web-app.md) |
| `TestBrowserBehindHTTPS` | WEB-222 | [09](09-web-app.md) |
| `TestBrowserChangePassword` | WEB-200 | [09](09-web-app.md) |
| `TestBrowserChangeProtection` | WEB-68 | [09](09-web-app.md) |
| `TestBrowserClipboard` | WEB-218 | [09](09-web-app.md) |
| `TestBrowserCreatePool` | WEB-47 | [09](09-web-app.md) |
| `TestBrowserCrossSite` | WEB-211 | [09](09-web-app.md) |
| `TestBrowserFilesInUse` | WEB-86 | [09](09-web-app.md) |
| `TestBrowserFilesSeveral` | WEB-115 | [09](09-web-app.md) |
| `TestBrowserGroups` | WEB-97 | [09](09-web-app.md) |
| `TestBrowserHowToConnect` | WEB-81 | [09](09-web-app.md) |
| `TestBrowserLoginLink` | WEB-15 | [09](09-web-app.md) |
| `TestBrowserLostFiles` | WEB-55 | [09](09-web-app.md) |
| `TestBrowserNodeLocksUnderAnOpenPage` | WEB-22 | [09](09-web-app.md) |
| `TestBrowserPhone` | WEB-214 | [09](09-web-app.md) |
| `TestBrowserPoolTrouble` | WEB-27 | [09](09-web-app.md) |
| `TestBrowserRotateKeys` | WEB-182 | [09](09-web-app.md) |
| `TestBrowserSessions` | WEB-197 | [09](09-web-app.md) |
| `TestBrowserSetupAutomatic` | WEB-03 | [09](09-web-app.md) |
| `TestBrowserSetupRecoveryKeyOnly` | WEB-04 | [09](09-web-app.md) |
| `TestBrowserSetupReload` | WEB-07 | [09](09-web-app.md) |
| `TestBrowserSetupWithTang` | WEB-05 | [09](09-web-app.md) |
| `TestBrowserSignIn` | WEB-08 | [09](09-web-app.md) |
| `TestBrowserSignOut` | WEB-16 | [09](09-web-app.md) |
| `TestBrowserTheme` | WEB-212 | [09](09-web-app.md) |
| `TestBrowserTwoTabs` | WEB-24 | [09](09-web-app.md) |
| `TestBrowserUnlockWithRecoveryKey` | WEB-18 | [09](09-web-app.md) |
| `TestBrowserUnreachable` | WEB-213 | [09](09-web-app.md) |
| `TestBrowserUploadOverAFile` | WEB-109 | [09](09-web-app.md) |

## 10.15 In-process tests

Gaps better closed below the bench: the daemon's own tests (D), the control plane's (S) or a package's (U). The detail row says which.

| Scenario | Closes | Detail |
| --- | --- | --- |
| `TestHTTPSServed` | OPS-40, OPS-42, OPS-44 | [08](08-daemon-operations.md) |
| `TestDriverCommand` | K8S-21 | [08](08-daemon-operations.md) |
| `TestEveryMigrationKeepsRows` | UPG-03 | [08](08-daemon-operations.md) |
| `TestHealthcheckOtherAddress` | OPS-04 | [08](08-daemon-operations.md) |
| `TestKeySlotsFileDamaged` | OPS-28 | [08](08-daemon-operations.md) |
| `TestKeySlotsFileMissing` | OPS-29 | [08](08-daemon-operations.md) |
| `TestLogLevels` | OBS-24 | [08](08-daemon-operations.md) |
| `TestMetricsEndpoints` | OBS-23 | [08](08-daemon-operations.md) |
| `TestMigrationInterrupted` | UPG-09 | [08](08-daemon-operations.md) |
| `TestNewerDataDirectoryRefused` | UPG-07 | [08](08-daemon-operations.md) |
| `TestOpenDamagedDatabases` | OPS-32 | [08](08-daemon-operations.md) |
| `TestPlacementsFromEachSchema` | UPG-05 | [08](08-daemon-operations.md) |
| `TestPortMapperTaken` | OPS-15 | [08](08-daemon-operations.md) |
| `TestPortsInUse` | OPS-14 | [08](08-daemon-operations.md) |
| `TestSecondDaemonRefused` | OPS-36 | [08](08-daemon-operations.md) |
| `TestSecureCookies` | OPS-41 | [08](08-daemon-operations.md) |
| `TestTLSFilesRefused` | OPS-43 | [08](08-daemon-operations.md) |
| `TestTLSHalfSet` | SEC-68 | [06](06-sign-in-users-security.md) |
| `TestTLSServes` | SEC-67 | [06](06-sign-in-users-security.md) |
| `TestTLSSignIn` | AUTH-09 | [06](06-sign-in-users-security.md) |
