# 7. The HTTP API, route by route

Part of the [end-to-end coverage plan](../COVERAGE.md), which explains the tiers (B the bench, D the daemon in process, K a real kernel or third-party client against an in-process adapter, S the control plane in process, U other in-process tests, W the web app's vitest tests), the statuses, and how far to trust this. Nothing was run to write it: every status comes from reading the tests as they were on 2026-12-11. "(unverified)" marks what was not confirmed in code.

`src/internal/adapter/httpapi/api.go` registers 188 routes, a method and a path each: the bench calls 130 of them, 125 with the answer or its effect checked and 5 only in cleanups whose answers are dropped or logged. The other 58 are never called from outside; in-process tests over HTTP (`src/internal/adapter/httpapi`) call 57 of them and no test calls the last, `DELETE /api/me/files/{share}/uploads/{id}`; the web app calls every route but seven. Calls were matched by method and path at each call site: every request in `test/e2e/runner` and `test/e2e/scenarios` (in the Bench column `x_test.go:N` is a scenario file and `runner/x.go:N` a helper), every `call` in the `httpapi` tests (the In-process column's files, unless a folder is named), and for the web app each `api.*` function of `web/src/api.ts`, its uses in the pages, and the `METHOD /path` keys the vitest tests give their fake server. "Called" means at least one call site fails its scenario on a wrong answer; only the `TestSmoke…` scenarios run on every push, `TestPool…`, `TestLoss…`, `TestRecovery…` and `TestK8s…` weekly, and `TestSpeed…` and `TestBrowse…` by hand.

## 7.1 State, setup and sign-in

| Route | Who | Bench | In-process (S) | Web app calls it | Status |
| --- | --- | --- | --- | --- | --- |
| `GET /api/state` | anyone | bootstrap waits for it and wants `setup_needed` (runner/bench.go:499); `TestRecoveryLevels` reads `locked` and `level` (recovery_test.go:903, 965) | `TestSessionFlow` (api_test.go), `TestSecurityRoutes` (api_test.go) +4 more | yes (`App.tsx`); vitest: `App.test.tsx` | Called |
| `POST /api/setup` | anyone | bootstrap (runner/bench.go:445); the new machine of `TestRecoveryFromTheClouds` (runner/losses.go:506; recovery_test.go:1032) | `TestSessionFlow` (api_test.go), `TestCSRFAndRouting` (api_test.go) +4 more | yes (`Auth.tsx`); vitest: `App.test.tsx`, `security.test.tsx` | Called |
| `POST /api/login` | anyone | `TestSmokeSignInBlocksAnAddress`: 401 `denied` ten times, then 429 `too_many` (signins_test.go:62, 66); `TestSmokeSecondStepSignIn`: `next: code` (secondstep_test.go:76); `TestSmokeWebAppUserRules` (users_test.go:59) +more | `TestSessionFlow` (api_test.go), `TestSecondStepRoutes` (secondstep_test.go) +3 more | yes (`Auth.tsx`); vitest: `App.test.tsx`, `secondstep.test.tsx` | Called |
| `POST /api/login/code` | anyone | `TestSmokeSecondStepSignIn`: a wrong code 403, the right one, a recovery code, 401 `start_again` after five wrong (secondstep_test.go:83, 90, 100 +3 more); `TestSmokeSecondStepRequired` (secondstep_test.go:258) | `TestSecondStepRoutes` (secondstep_test.go), `TestSecondStepUnlock` (secondstep_test.go) | yes (`Auth.tsx`); vitest: `secondstep.test.tsx` | Called |
| `POST /api/login/setup` | anyone | `TestSmokeSecondStepRequired` (secondstep_test.go:247) | `TestSecondStepRoutes` (secondstep_test.go) | yes (`Auth.tsx`); vitest: `secondstep.test.tsx` | Called |
| `POST /api/logout` | anyone | none | `TestSessionFlow` (api_test.go), `TestSSOSignIn` (sso_test.go) | yes (`App.tsx`, `SignIns.tsx`); vitest: `App.test.tsx`, `pages.test.tsx` +1 more | Not called |
| `POST /api/unlock` | anyone | `TestRecoveryLevels`, with the administrator's name and password (runner/levels.go:137; recovery_test.go:935) | `TestSecurityRoutes` (api_test.go), `TestSecondStepUnlock` (secondstep_test.go) | yes (`Auth.tsx`); vitest: `App.test.tsx`, `secondstep.test.tsx` +1 more | Called |
| `GET /api/auth/oidc/start` | anyone | none: the bench has no identity provider | `TestSSOSignIn` (sso_test.go), `TestSSOCallbackChecks` (sso_test.go) +1 more | yes (`Auth.tsx`, `KeySlots.tsx` +1 more); vitest: `App.test.tsx`, `pages.test.tsx` | Not called |
| `GET /api/auth/oidc/callback` | anyone | none | `TestSSOSignIn`, `TestSSOCallbackChecks` (sso_test.go) | no: the identity provider sends the browser there | Not called |
| `GET /api/auth/link` | anyone | none | `TestLoginLinkRoute` (sso_test.go) | no: the browser opens the address `tritond login-link` prints | Not called |

## 7.2 Me

| Route | Who | Bench | In-process (S) | Web app calls it | Status |
| --- | --- | --- | --- | --- | --- |
| `GET /api/me` | user | `TestSmokeWebAppUserRules`: name and role (users_test.go:67, 136); `TestSmokeSecondStepSignIn` (secondstep_test.go:42); `TestSmokeSignInSessions`: 401 once signed out (signins_test.go:250) | `TestSessionFlow` (api_test.go), `TestSecurityRoutes` (api_test.go) +8 more | no: the app reads the user from `GET /api/state` | Called |
| `GET /api/me/shares` | user | none | `TestUsersInTheWebApp` (users_test.go), `TestPublicLinkRoutes` (publiclinks_test.go) +2 more | yes (`Files.tsx`, `MyShares.tsx` +1 more); vitest: `App.test.tsx`, `files.test.tsx` +4 more | Not called |
| `POST /api/me/share-password` | user | none | `TestSSOSignIn` (sso_test.go) | yes (`MyShares.tsx`); vitest: `App.test.tsx` | Not called |
| `POST /api/me/smb-password` | user | none | `TestSMBAndNFS` (protocols_test.go) | yes (`MyShares.tsx`); vitest: `pages.test.tsx` | Not called |
| `DELETE /api/me/smb-password` | user | none | `TestSMBAndNFS` (protocols_test.go) | yes (`MyShares.tsx`); vitest: `pages.test.tsx` | Not called |
| `GET /api/me/s3-keys` | user | none | `TestS3Keys` (protocols_test.go) | yes (`S3Keys.tsx`); vitest: `myfiles.test.tsx`, `s3.test.tsx` | Not called |
| `POST /api/me/s3-keys` | user | none | `TestS3Keys` (protocols_test.go) | yes (`S3Keys.tsx`); vitest: `s3.test.tsx` | Not called |
| `DELETE /api/me/s3-keys/{key}` | user | none | `TestS3Keys` (protocols_test.go) | yes (`S3Keys.tsx`); vitest: `s3.test.tsx` | Not called |
| `POST /api/me/password` | user | `TestSmokeWebAppUserRules`: a wrong current password 403, then changed (users_test.go:128); `TestSmokeAuditLog` (audit_test.go:49) | `TestChangeOwnPassword` (users_test.go), `TestAuditRoutes` (audit_test.go) | yes (`Settings.tsx`); vitest: `myfiles.test.tsx` | Called |
| `GET /api/me/sessions` | user | `TestSmokeSignInSessions` (signins_test.go:268) | `TestSessionsAPI` (signins_test.go) | yes (`SignIns.tsx`); vitest: `myfiles.test.tsx`, `pages.test.tsx` +2 more | Called |
| `DELETE /api/me/sessions/{id}` | user | `TestSmokeSignInSessions` (signins_test.go:290) | `TestSessionsAPI` (signins_test.go) | yes (`SignIns.tsx`); vitest: `signins.test.tsx` | Called |
| `POST /api/me/sessions/sign-out-others` | user | `TestSmokeSignInSessions`: `signed_out` is 1 (signins_test.go:302) | `TestSessionsAPI` (signins_test.go) | yes (`SignIns.tsx`); vitest: `signins.test.tsx` | Called |
| `GET /api/me/second-step` | user | `TestSmokeSecondStepSignIn`: recovery codes left (secondstep_test.go:114); `TestSmokeSecondStepRequired` (secondstep_test.go:266) | `TestSecondStepRoutes` (secondstep_test.go) | yes (`SecondStep.tsx`); vitest: `myfiles.test.tsx`, `pages.test.tsx` +1 more | Called |
| `POST /api/me/second-step/start` | user | `TestSmokeSecondStepSignIn` (runner/secondstep.go:120; secondstep_test.go:53); `TestSmokeSecondStepAppPasswords` (secondstep_test.go:191) | `TestSecondStepRoutes` (secondstep_test.go), `TestSecondStepUnlock` (secondstep_test.go) | yes (`SecondStep.tsx`); vitest: `secondstep.test.tsx` | Called |
| `POST /api/me/second-step/confirm` | user | the same two scenarios (runner/secondstep.go:134; secondstep_test.go:53, 191) | `TestSecondStepRoutes` (secondstep_test.go), `TestSecondStepUnlock` (secondstep_test.go) | yes (`SecondStep.tsx`); vitest: `secondstep.test.tsx` | Called |
| `POST /api/me/second-step/off` | user | `TestSmokeSecondStepRequired`, only the refusal: 409 while a step is required (secondstep_test.go:269) | `TestSecondStepRoutes` (secondstep_test.go) | yes (`SecondStep.tsx`); vitest: `secondstep.test.tsx` | Called |
| `POST /api/me/second-step/recovery-codes` | user | none | `TestSecondStepRoutes` (secondstep_test.go) | yes (`SecondStep.tsx`); vitest: `secondstep.test.tsx` | Not called |
| `GET /api/me/app-passwords` | user | `TestSmokeSecondStepAppPasswords` (secondstep_test.go:202) | `TestSecondStepRoutes` (secondstep_test.go) | yes (`SecondStep.tsx`); vitest: `myfiles.test.tsx`, `pages.test.tsx` +1 more | Called |
| `POST /api/me/app-passwords` | user | `TestSmokeSecondStepAppPasswords` (secondstep_test.go:182) | `TestSecondStepRoutes` (secondstep_test.go) | yes (`SecondStep.tsx`); vitest: `secondstep.test.tsx` | Called |
| `DELETE /api/me/app-passwords/{id}` | user | `TestSmokeSecondStepAppPasswords` (secondstep_test.go:211) | `TestSecondStepRoutes` (secondstep_test.go) | yes (`SecondStep.tsx`); vitest: `secondstep.test.tsx` | Called |
| `GET /api/me/activity` | user | `TestSmokeAuditLog` (runner/audit.go:70; audit_test.go:99) | `TestAuditRoutes` (audit_test.go) | yes (`Activity.tsx`); vitest: `activity.test.tsx`, `myfiles.test.tsx` +2 more | Called |

## 7.3 My files (a share)

| Route | Who | Bench | In-process (S) | Web app calls it | Status |
| --- | --- | --- | --- | --- | --- |
| `GET /api/me/files/{share}` | user | `TestSmokeWebAppUserRules`: a listing, and 403 `volume_locked` (runner/clients.go:198; users_test.go:81, 121); `TestBrowseListingsWebAppUser`, speed suite (runner/browse.go:108) | `TestUsersInTheWebApp` (users_test.go), `TestOpenShare` (users_test.go) | yes (`Files.tsx`, `MoveDialog.tsx`); vitest: `App.test.tsx`, `links.test.tsx` +1 more | Called |
| `DELETE /api/me/files/{share}` | user | `TestSmokeTrashAndRestore` (runner/files.go:109; files_test.go:120); `TestSmokeWebAppUserRules`: 403 on a read-only share (users_test.go:98) | `TestUsersInTheWebApp` (users_test.go), `TestShareTrashAndUploads` (files_test.go) | yes (`Files.tsx`); vitest: `myfiles.test.tsx` | Called |
| `GET /api/me/files/{share}/content` | user | `TestSmokeWebAppUser` (runner/clients.go:219; smoke_test.go:20); `TestSmokeWebAppUserRules` (users_test.go:85, 163) | `TestUsersInTheWebApp` (users_test.go), `TestCopyRoutes` (copies_test.go) | yes (`Files.tsx`, `FileViewer.tsx`); vitest: `myfiles.test.tsx` | Called |
| `PUT /api/me/files/{share}/content` | user | `TestSmokeWebAppUser` (runner/clients.go:167; smoke_test.go:20); `TestSmokeWebAppUserRules`: 403 `denied`, then a write (users_test.go:104, 115) | `TestUsersInTheWebApp` (users_test.go), `TestShareTrashAndUploads` (files_test.go) | yes (`uploads.ts`); vitest: `myfiles.test.tsx` | Called |
| `POST /api/me/files/{share}/mkdir` | user | `TestSmokeWebAppUser` (runner/clients.go:156; smoke_test.go:20); `TestSmokeWebAppUserRules`: 403 (users_test.go:96) | `TestUsersInTheWebApp` (users_test.go) | yes (`Files.tsx`); vitest: `myfiles.test.tsx` | Called |
| `POST /api/me/files/{share}/move` | user | `TestSmokeWebAppUserRules`, only the refusal: 403 `denied` on a read-only share (users_test.go:97) | `TestUsersInTheWebApp` (users_test.go) | yes (`Files.tsx`, `MoveDialog.tsx`); vitest: `myfiles.test.tsx` | Called |
| `POST /api/me/files/{share}/copy` | user | `TestSmokeCopiesShareBlocks` (runner/copies.go:23; copies_test.go:70) | `TestCopyRoutes` (copies_test.go) | yes (`CopyDialog.tsx`); no vitest test for a share (the same code is tested for a volume) | Called |
| `POST /api/me/files/{share}/open` | user | `TestSmokeWebAppUserRules`: the old password 403, the new one opens (users_test.go:148) | `TestOpenShare` (users_test.go) | yes (`Volumes.tsx`); vitest: `myfiles.test.tsx` | Called |
| `GET /api/me/files/{share}/trash` | user | `TestSmokeTrashAndRestore` (runner/files.go:125; files_test.go:108, 123) | `TestShareTrashAndUploads` (files_test.go) | yes (`Trash.tsx`); vitest: `files.test.tsx` | Called |
| `DELETE /api/me/files/{share}/trash` | user | none | `TestShareTrashAndUploads` (files_test.go) | yes (`Trash.tsx`); no vitest test for a share (the same code is tested for a volume) | Not called |
| `POST /api/me/files/{share}/trash/{id}/restore` | user | `TestSmokeTrashAndRestore` (runner/files.go:135; files_test.go:112) | `TestShareTrashAndUploads` (files_test.go) | yes (`Trash.tsx`); no vitest test for a share (the same code is tested for a volume) | Called |
| `DELETE /api/me/files/{share}/trash/{id}` | user | `TestSmokeTrashAndRestore` (runner/files.go:141; files_test.go:127) | `TestShareTrashAndUploads` (files_test.go) | yes (`Trash.tsx`); no vitest test for a share (the same code is tested for a volume) | Called |
| `POST /api/me/files/{share}/uploads` | user | none | `TestShareTrashAndUploads` (files_test.go) | yes (`uploads.ts`); no vitest test for a share (the same code is tested for a volume) | Not called |
| `GET /api/me/files/{share}/uploads/{id}` | user | none | `TestShareTrashAndUploads` (files_test.go) | yes (`uploads.ts`); no vitest test for a share (the same code is tested for a volume) | Not called |
| `PUT /api/me/files/{share}/uploads/{id}` | user | none | `TestShareTrashAndUploads` (files_test.go) | yes (`uploads.ts`); no vitest test for a share (the same code is tested for a volume) | Not called |
| `POST /api/me/files/{share}/uploads/{id}/finish` | user | none | `TestShareTrashAndUploads` (files_test.go) | yes (`uploads.ts`); no vitest test for a share (the same code is tested for a volume) | Not called |
| `DELETE /api/me/files/{share}/uploads/{id}` | user | none | none for a share; `TestUploadInPiecesRoutes` (files_test.go) cancels a volume's through the same handler | yes (`uploads.ts`); no vitest test for a share (the same code is tested for a volume) | Not called |
| `GET /api/me/files/{share}/search` | user | `TestSmokeSearchByName` (runner/files.go:241; files_test.go:303) | `TestSearchRoute` (files_test.go) | yes (`Files.tsx`); no vitest test for a share (the same code is tested for a volume) | Called |
| `GET /api/me/files/{share}/zip` | user | none | `TestZipRoute` (files_test.go) | yes (`Files.tsx`); no vitest test for a share (the same code is tested for a volume) | Not called |
| `GET /api/me/files/{share}/thumbnail` | user | `TestSmokeThumbnails` (runner/copies.go:78; copies_test.go:192) | `TestThumbnailRoute` (thumbs_test.go) | yes (`Files.tsx`); no vitest test for a share (the same code is tested for a volume) | Called |

## 7.4 Public links

| Route | Who | Bench | In-process (S) | Web app calls it | Status |
| --- | --- | --- | --- | --- | --- |
| `GET /api/me/links` | user | `TestSmokePublicLinks`: the download count, and none left (runner/links.go:70; links_test.go:234, 254) | `TestPublicLinkRoutes` (publiclinks_test.go) | yes (`Links.tsx`); vitest: `links.test.tsx` | Called |
| `POST /api/me/links` | user | `TestSmokePublicLinks`: 409 while links are off, 403 in a share that allows none, a folder link, an administrator's file link with a password (runner/links.go:49, 63; links_test.go:70, 76, 86 +1 more) | `TestPublicLinkRoutes` (publiclinks_test.go) | yes (`Links.tsx`); vitest: `links.test.tsx` | Called |
| `PATCH /api/me/links/{id}` | user | `TestSmokePublicLinks`: `expires`, then `never` (runner/links.go:78; links_test.go:188, 200) | `TestPublicLinkRoutes` (publiclinks_test.go) | yes (`Links.tsx`); vitest: `links.test.tsx` | Called |
| `DELETE /api/me/links/{id}` | user | `TestSmokePublicLinks` (runner/links.go:84; links_test.go:228) | `TestPublicLinkRoutes` (publiclinks_test.go) | yes (`Links.tsx`); vitest: `links.test.tsx` | Called |
| `GET /api/links` | admin | `TestSmokePublicLinks` (runner/links.go:56; links_test.go:176) | `TestPublicLinkRoutes` (publiclinks_test.go) | yes (`Links.tsx`); vitest: `links.test.tsx` | Called |
| `DELETE /api/links/{id}` | admin | none | `TestPublicLinkRoutes` (publiclinks_test.go) | yes (`Links.tsx`); vitest: `links.test.tsx` | Not called |
| `GET /api/settings/links` | admin | none | `TestPublicLinkRoutes` (publiclinks_test.go) | yes (`Files.tsx`, `Links.tsx`); vitest: `links.test.tsx`, `pages.test.tsx` | Not called |
| `PUT /api/settings/links` | admin | `TestSmokePublicLinks`: on, off, on (runner/links.go:42; links_test.go:73, 208, 214) | `TestPublicLinkRoutes` (publiclinks_test.go) | yes (`Links.tsx`); vitest: `links.test.tsx` | Called |
| `GET /api/l/{code}` | anyone | `TestSmokePublicLinks`: 200, 410 `link_expired`, 404 `link_gone` (links_test.go:95, 192, 211 +1 more) | `TestPublicLinkRoutes` (publiclinks_test.go) | yes (`PublicLink.tsx`); vitest: `links.test.tsx` | Called |
| `POST /api/l/{code}/password` | anyone | `TestSmokePublicLinks`: 401 `link_wrong`, then 204 (links_test.go:164, 167) | `TestPublicLinkRoutes` (publiclinks_test.go) | yes (`PublicLink.tsx`); vitest: `links.test.tsx` | Called |
| `GET /api/l/{code}/files` | anyone | `TestSmokePublicLinks` (links_test.go:99, 231) | `TestPublicLinkRoutes` (publiclinks_test.go) | yes (`PublicLink.tsx`); vitest: `links.test.tsx` | Called |
| `GET /api/l/{code}/content` | anyone | `TestSmokePublicLinks`: two ranges, a climb out refused, 401 `link_password` (links_test.go:106, 107, 144 +more) | `TestPublicLinkRoutes` (publiclinks_test.go) | yes (`PublicLink.tsx`); vitest: `links.test.tsx` | Called |
| `GET /api/l/{code}/zip` | anyone | `TestSmokePublicLinks` (links_test.go:111) | `TestPublicLinkRoutes` (publiclinks_test.go) | yes (`PublicLink.tsx`); vitest: `links.test.tsx` | Called |
| `GET /api/l/{code}/thumbnail` | anyone | none | `TestPublicLinkRoutes` (publiclinks_test.go) | yes (`PublicLink.tsx`); vitest: `links.test.tsx` | Not called |

## 7.5 Accounts

| Route | Who | Bench | In-process (S) | Web app calls it | Status |
| --- | --- | --- | --- | --- | --- |
| `GET /api/providers` | admin | none | `TestNASWorkflow` (api_test.go) | yes (`Accounts.tsx`); vitest: `App.test.tsx`, `pages.test.tsx` +2 more | Not called |
| `GET /api/accounts` | admin | `TestPoolOneDriveDeletesLeaveNoRecycleBin`: `bin` and `used` (pool_test.go:486); `TestSmokeWebAppUserRules`: 403 `admin_only` for a user (users_test.go:73) | `TestNASWorkflow` (api_test.go), `TestCSRFAndRouting` (api_test.go) +5 more | yes (`Accounts.tsx`, `Dashboard.tsx` +1 more); vitest: `App.test.tsx`, `pages.test.tsx` +2 more | Called |
| `POST /api/accounts` | admin | bootstrap, the S3 and folder accounts (runner/bench.go:584); `TestSmokeAccountsHaveASize`: 400 without a size (sizes_test.go:63) | `TestNASWorkflow` (api_test.go) | yes (`Accounts.tsx`); vitest: `pages.test.tsx` | Called |
| `POST /api/accounts/test` | admin | none | `TestNASWorkflow` (api_test.go) | yes (`Accounts.tsx`); vitest: `pages.test.tsx` | Not called |
| `POST /api/accounts/google` | admin | bootstrap, each Drive account (runner/bench.go:264) | `TestGoogleSignInRedirects` (api_test.go) | yes (`Accounts.tsx`); vitest: `pages.test.tsx` | Called |
| `POST /api/accounts/microsoft` | admin | bootstrap, each OneDrive account, in the suites that have one (runner/bench.go:322) | `TestMicrosoftSignInRedirects` (api_test.go) | yes (`Accounts.tsx`); vitest: `pages.test.tsx` | Called |
| `POST /api/accounts/{name}/refresh` | admin | `TestPoolOneDriveDeletesLeaveNoRecycleBin` (runner/pool.go:128; pool_test.go:463); the pool and loss scenarios' helpers (pool_test.go:646; losses_test.go:565) | `TestNASWorkflow` (api_test.go) | yes (`Accounts.tsx`); vitest: `pages.test.tsx` | Called |
| `POST /api/accounts/{name}/google` | admin | `TestLossDriveCredentialsRevoked`: another Google account refused, then the right one (runner/bench.go:358; losses_test.go:401, 411) | `TestGoogleSignInRedirects` (api_test.go), `TestMicrosoftSignInRedirects` (api_test.go) | yes (`Accounts.tsx`); vitest: `pages.test.tsx` | Called |
| `POST /api/accounts/{name}/microsoft` | admin | `TestLossOneDriveSignInRevoked` (runner/bench.go:358; losses_test.go:487) | `TestMicrosoftSignInRedirects` (api_test.go) | yes (`Accounts.tsx`); vitest: `pages.test.tsx` | Called |
| `PUT /api/accounts/{name}/credentials` | admin | `TestLossS3CredentialsRevoked`: a mistyped key refused, then the new key (runner/losses.go:106; losses_test.go:444, 450) | `TestGoogleSignInRedirects` (api_test.go), only the 400 for a Drive account | yes (`Accounts.tsx`); vitest: `pages.test.tsx` | Called |
| `POST /api/accounts/{name}/speedtest` | admin | none | `TestSpeedTestAndPerformance` (performance_test.go) | yes (`speed.tsx`); vitest: `speed.test.tsx` | Not called |
| `GET /api/performance` | admin | none | `TestSpeedTestAndPerformance` (performance_test.go) | yes (`speed.tsx`); vitest: `speed.test.tsx` | Not called |
| `PATCH /api/accounts/{name}` | admin | `TestSmokeDailyUploadLimit`: `daily_upload` (runner/pool.go:122; limits_test.go:95, 142); `TestSmokeAccountsHaveASize`: `quota: 0` is 400 (sizes_test.go:66); `TestPoolAutoRebalance`: `auto_rebalance` (pool_test.go:168) +more | `TestNASWorkflow` (api_test.go) | yes (`Accounts.tsx`, `Space.tsx`); vitest: `pages.test.tsx`, `space.test.tsx` | Called |
| `GET /api/accounts/{name}/traffic` | admin | `TestSmokeTrafficMatchesTheClouds`, `days=1` (runner/pool.go:134; traffic_test.go:40) | `TestNASWorkflow` (api_test.go) | yes (`Traffic.tsx`); vitest: `space.test.tsx` | Called |
| `DELETE /api/accounts/{name}` | admin | none | `TestNASWorkflow` (api_test.go), only its 409 | yes (`Accounts.tsx`); vitest: `pages.test.tsx` | Not called |
| `GET /api/oauth/google/callback` | admin | bootstrap: the runner follows Google's redirect back and wants `added=` (runner/bench.go:413); `TestLossDriveCredentialsRevoked` (losses_test.go:401, 411) | `TestGoogleSignInRedirects` (api_test.go) | no: Google sends the browser there | Called |
| `GET /api/oauth/microsoft/callback` | admin | bootstrap, the same way (runner/bench.go:413); `TestLossOneDriveSignInRevoked` (losses_test.go:487) | `TestMicrosoftSignInRedirects` (api_test.go) | no: Microsoft sends the browser there | Called |
| `GET /api/settings/google` | admin | none | `TestGoogleSignInRedirects` (api_test.go) | yes (`Settings.tsx`); vitest: `App.test.tsx`, `pages.test.tsx` +1 more | Not called |
| `PUT /api/settings/google` | admin | bootstrap (runner/bench.go:558) | `TestGoogleSignInRedirects` (api_test.go) | yes (`Settings.tsx`); vitest: `pages.test.tsx` | Called |
| `GET /api/settings/microsoft` | admin | none | `TestMicrosoftSignInRedirects` (api_test.go) | yes (`Settings.tsx`); vitest: `App.test.tsx`, `pages.test.tsx` +1 more | Not called |
| `PUT /api/settings/microsoft` | admin | bootstrap (runner/bench.go:288); `TestLossMicrosoftClientSecretExpired`: a new secret (losses_test.go:539) | `TestMicrosoftSignInRedirects` (api_test.go) | yes (`Settings.tsx`); vitest: `pages.test.tsx` | Called |

## 7.6 Pool

| Route | Who | Bench | In-process (S) | Web app calls it | Status |
| --- | --- | --- | --- | --- | --- |
| `GET /api/pool` | admin | `TestSmokeDataReachesTheClouds` (smoke_test.go:63); `TestSmokeAccountsHaveASize` (runner/pool.go:105; sizes_test.go:25); every wait for uploads to settle (runner/measure.go:187) +more | `TestNASWorkflow` (api_test.go) | yes (`App.tsx`, `Dashboard.tsx` +2 more); vitest: `App.test.tsx`, `api.test.ts` +5 more | Called |
| `POST /api/pool` | admin | bootstrap (runner/bench.go:448) | `TestNASWorkflow` (api_test.go), `TestPrivateVolumeRoutes` (api_test.go) +15 more | yes (`Pool.tsx`); vitest: `pages.test.tsx` | Called |
| `PATCH /api/pool` | admin | none | `TestRenamePoolRoute` (pool_test.go) | yes (`Pool.tsx`); vitest: `pages.test.tsx` | Not called |
| `POST /api/pool/accounts` | admin | `TestPoolRebalanceAfterAddingAnAccount` (pool_test.go:37); `TestPoolOneDriveDeletesLeaveNoRecycleBin` (pool_test.go:406) | `TestNASWorkflow` (api_test.go) | yes (`Pool.tsx`); vitest: `pages.test.tsx` | Called |
| `POST /api/pool/accounts/{name}/drain` | admin | `TestPoolOneDriveDeletesLeaveNoRecycleBin`, `draining: true` (pool_test.go:416) | `TestNASWorkflow` (api_test.go), only its 409 | yes (`Pool.tsx`); vitest: `pages.test.tsx` | Called |
| `DELETE /api/pool/accounts/{name}` | admin | `TestPoolOneDriveDeletesLeaveNoRecycleBin` (pool_test.go:435) | `TestNASWorkflow` (api_test.go), only its 409 | yes (`Pool.tsx`); vitest: `pages.test.tsx` | Called |
| `POST /api/pool/scan` | admin | `TestRecoveryFromTheClouds`, on the new machine (runner/losses.go:508; recovery_test.go:1032) | `TestNASWorkflow` (api_test.go) | yes (`Pool.tsx`); vitest: `pages.test.tsx` | Called |
| `POST /api/pool/import` | admin | `TestRecoveryFromTheClouds` (runner/losses.go:522; recovery_test.go:1032) | `TestNASWorkflow` (api_test.go) | yes (`Pool.tsx`); vitest: `pages.test.tsx` | Called |
| `POST /api/pool/scrub` | admin | the loss scenarios, light and deep (runner/losses.go:273; losses_test.go:151, 170, 816) | `TestNASWorkflow` (api_test.go) | yes (`Pool.tsx`); vitest: `pages.test.tsx` | Called |
| `GET /api/pool/lost` | admin | `TestLossBeyondTolerance` (runner/losses.go:237; losses_test.go:836) | none over HTTP; `TestLostFilesShown` (server/lost_test.go) calls `Server.LostFiles` | yes (`Pool.tsx`); vitest: `pages.test.tsx` | Called |
| `POST /api/pool/rebalance` | admin | `TestPoolRebalancePausesAtDailyLimits` (pool_test.go:100); the pool scenarios' `rebalance` helper (pool_test.go:615) | `TestNASWorkflow` (api_test.go) | yes (`Space.tsx`); vitest: `space.test.tsx` | Called |
| `DELETE /api/pool/rebalance` | admin | `TestPoolRebalancePausesAtDailyLimits`, in its cleanup; the answer is dropped (pool_test.go:97) | `TestNASWorkflow` (api_test.go) | yes (`Space.tsx`); vitest: `space.test.tsx` | Called, outcome not checked |
| `POST /api/pool/snapshot` | admin | `TestRecoveryFromTheClouds`: the import then brings back what the snapshot saw (recovery_test.go:997); the loss scenarios, before a deep scrub (losses_test.go:166, 250) | `TestNASWorkflow` (api_test.go) | yes (`Pool.tsx`); vitest: `pages.test.tsx` | Called |
| `GET /api/profiles` | admin | none | `TestNASWorkflow` (api_test.go) | yes (`Pool.tsx`, `Volumes.tsx`); vitest: `App.test.tsx`, `pages.test.tsx` +4 more | Not called |

## 7.7 Volumes and snapshots

| Route | Who | Bench | In-process (S) | Web app calls it | Status |
| --- | --- | --- | --- | --- | --- |
| `GET /api/volumes` | admin | `TestSmokeVolumeRenamed` (runner/volumes.go:107; rename_test.go:78); `TestRecoveryPrivateVolumeAfterARestart`: `locked` (runner/private.go:98; recovery_test.go:127); `TestRecoveryLevels`: 503 `node_locked` (recovery_test.go:909) +more | `TestNASWorkflow` (api_test.go), `TestPrivateVolumeRoutes` (api_test.go) +2 more | yes (`CopyDialog.tsx`, `Dashboard.tsx` +3 more); vitest: `App.test.tsx`, `disks.test.tsx` +10 more | Called |
| `POST /api/volumes` | admin | bootstrap (runner/bench.go:449); `TestSmokeVolumeRenamed` (runner/volumes.go:23; rename_test.go:28, 140); private ones (runner/private.go:18, 45; users_test.go:53) +more | `TestNASWorkflow` (api_test.go), `TestPrivateVolumeRoutes` (api_test.go) +17 more | yes (`Volumes.tsx`); vitest: `api.test.ts`, `pages.test.tsx` | Called |
| `PATCH /api/volumes/{name}` | admin | `TestSmokeVolumeRenamed`: `name` (runner/volumes.go:155; rename_test.go:76); the three `TestPoolProtectionChange…`: `profile` (runner/volumes.go:150; pool_test.go:229, 276, 342) | `TestNASWorkflow` (api_test.go), `TestChangeVolumeRoutes` (api_test.go) +2 more | yes (`Volumes.tsx`, `Snapshots.tsx`); vitest: `pages.test.tsx`, `snapshots.test.tsx` | Called |
| `DELETE /api/volumes/{name}` | admin | cleanups only; the answer is dropped or logged (runner/volumes.go:60, from rename_test.go:33, copies_test.go:139, pool_test.go:508 +2 more; users_test.go:54) | `TestNASWorkflow` (api_test.go), `TestSnapshots` (snapshots_test.go) | yes (`Volumes.tsx`); vitest: `pages.test.tsx` | Called, outcome not checked |
| `GET /api/volumes/{name}/snapshots` | admin | none | `TestSnapshots` (snapshots_test.go) | yes (`Files.tsx`, `Snapshots.tsx`); vitest: `pages.test.tsx`, `snapshots.test.tsx` | Not called |
| `POST /api/volumes/{name}/snapshots` | admin | none | `TestSnapshots` (snapshots_test.go), `TestAuditFileBrowser` (audit_test.go) +3 more | yes (`Snapshots.tsx`); vitest: `snapshots.test.tsx` | Not called |
| `DELETE /api/volumes/{name}/snapshots/{id}` | admin | none | `TestSnapshots` (snapshots_test.go) | yes (`Snapshots.tsx`); vitest: `snapshots.test.tsx` | Not called |
| `POST /api/volumes/{name}/open` | user | `TestRecoveryPrivateVolumeAfterARestart` (runner/private.go:120; recovery_test.go:185); `TestRecoveryDiskOnALockedVolume` (recovery_test.go:441) | `TestPrivateVolumeRoutes` (api_test.go) | yes (`Volumes.tsx`); vitest: `pages.test.tsx` | Called |
| `POST /api/volumes/{name}/lock` | user | `TestSmokeWebAppUserRules` (runner/private.go:114; users_test.go:118); `TestRecoveryPrivateVolumeAfterARestart` (recovery_test.go:180) +1 more | `TestPrivateVolumeRoutes` (api_test.go), `TestServiceAccountRoutes` (api_test.go) +1 more | yes (`Volumes.tsx`); vitest: `pages.test.tsx` | Called |
| `POST /api/volumes/{name}/private` | admin | `TestRecoveryVolumeMadePrivateAfterARestart` (runner/volumes.go:161; recovery_test.go:484) | `TestChangeVolumeRoutes` (api_test.go) | yes (`Volumes.tsx`); vitest: `pages.test.tsx` | Called |

## 7.8 Users and service accounts

| Route | Who | Bench | In-process (S) | Web app calls it | Status |
| --- | --- | --- | --- | --- | --- |
| `GET /api/users` | admin | `TestSmokeSecondStepSignIn`: `second_step` (secondstep_test.go:65); `TestSmokeWebAppUserRules`: 403 for a user (users_test.go:73) | `TestNASWorkflow` (api_test.go), `TestSecurityRoutes` (api_test.go) +4 more | yes (`Permissions.tsx`, `Shares.tsx`); vitest: `App.test.tsx`, `api.test.ts` +6 more | Called |
| `POST /api/users` | admin | bootstrap (runner/bench.go:450); `TestSmokeAuditLog` (audit_test.go:36); `TestSmokeWebAppUserRules` (users_test.go:41) +6 more | `TestNASWorkflow` (api_test.go), `TestSecurityRoutes` (api_test.go) +17 more | yes (`Shares.tsx`); vitest: `pages.test.tsx` | Called |
| `POST /api/service-accounts` | admin | `TestRecoveryServiceAccountAfterARestart` (runner/private.go:41; recovery_test.go:544); `TestK8sPodThroughARestart` (k8s_test.go:35); `TestK8sTokenRefused` (k8s_test.go:172) | `TestServiceAccountRoutes` (api_test.go) | yes (`Shares.tsx`); vitest: `pages.test.tsx` | Called |
| `POST /api/service-accounts/{name}/token` | admin | `TestK8sTokenRefused` (runner/k8s.go:299; k8s_test.go:184) | `TestServiceAccountRoutes` (api_test.go) | yes (`Shares.tsx`); vitest: `pages.test.tsx` | Called |
| `GET /api/service/shares` | service token | none | `TestServiceAccountRoutes` (api_test.go) | no: for a service account's token | Not called |
| `POST /api/service/open` | service token | `TestRecoveryServiceAccountAfterARestart` (runner/private.go:73; recovery_test.go:624); the CSI driver itself in the two k8s scenarios | `TestServiceAccountRoutes` (api_test.go) | no: for a service account's token (the CSI driver calls it) | Called |
| `PATCH /api/users/{name}` | admin | none | `TestNASWorkflow` (api_test.go), `TestServiceAccountRoutes` (api_test.go) | yes (`Shares.tsx`); vitest: `pages.test.tsx` | Not called |
| `DELETE /api/users/{name}` | admin | cleanups only; the answer is dropped (audit_test.go:39; secondstep_test.go:38; signins_test.go:48 +5 more) | `TestNASWorkflow` (api_test.go) | yes (`Shares.tsx`); vitest: `pages.test.tsx` | Called, outcome not checked |
| `POST /api/users/{name}/sign-out` | admin | `TestSmokeSignInSessions`: `signed_out` is 1 (signins_test.go:310) | `TestSessionsAPI` (signins_test.go) | yes (`Shares.tsx`); vitest: `signins.test.tsx` | Called |
| `POST /api/users/{name}/second-step/off` | admin | `TestSmokeSecondStepSignIn` (runner/secondstep.go:147; secondstep_test.go:133) | `TestSecondStepRoutes` (secondstep_test.go) | yes (`Shares.tsx`); vitest: `secondstep.test.tsx` | Called |
| `POST /api/users/{name}/smb-password` | admin | bootstrap; the SMB clients then sign in with it (runner/bench.go:519) | `TestSMBAndNFS` (protocols_test.go) | yes (`Shares.tsx`); vitest: `pages.test.tsx` | Called |
| `DELETE /api/users/{name}/smb-password` | admin | none | `TestSMBAndNFS` (protocols_test.go) | yes (`Shares.tsx`); vitest: `pages.test.tsx` | Not called |
| `GET /api/users/{name}/s3-keys` | admin | none | `TestS3Keys` (protocols_test.go) | yes (`S3Keys.tsx`); vitest: `s3.test.tsx` | Not called |
| `POST /api/users/{name}/s3-keys` | admin | bootstrap; the S3 clients then use the key (runner/bench.go:520) | `TestS3Keys` (protocols_test.go) | yes (`S3Keys.tsx`); vitest: `s3.test.tsx` | Called |
| `DELETE /api/users/{name}/s3-keys/{key}` | admin | none | `TestS3Keys` (protocols_test.go) | yes (`S3Keys.tsx`); no vitest test | Not called |

## 7.9 Shares

| Route | Who | Bench | In-process (S) | Web app calls it | Status |
| --- | --- | --- | --- | --- | --- |
| `GET /api/shares` | admin | `TestSmokeWebAppUserRules`, only the refusal: 403 `admin_only` for a user (users_test.go:73); the administrator's list is read only in cleanups (runner/volumes.go:50) | `TestNASWorkflow` (api_test.go) | yes (`Dashboard.tsx`, `Shares.tsx`); vitest: `App.test.tsx`, `locks.test.tsx` +6 more | Called |
| `POST /api/shares` | admin | bootstrap, twice (runner/bench.go:453, 456); `TestSmokeAuditLog` (audit_test.go:40); `TestSmokePublicLinks` (links_test.go:54) +more | `TestNASWorkflow` (api_test.go), `TestServiceAccountRoutes` (api_test.go) +11 more | yes (`Shares.tsx`); vitest: `pages.test.tsx` | Called |
| `PUT /api/shares/{name}` | admin | `TestSmokePublicLinks`: `links: true` (links_test.go:79) | `TestNASWorkflow` (api_test.go), `TestSMBAndNFS` (protocols_test.go) | yes (`Shares.tsx`); vitest: `pages.test.tsx`, `permissions.test.tsx` | Called |
| `DELETE /api/shares/{name}` | admin | cleanups only; the answer is dropped (audit_test.go:44; links_test.go:62; runner/volumes.go:55 +2 more) | `TestNASWorkflow` (api_test.go) | yes (`Shares.tsx`); vitest: `api.test.ts`, `pages.test.tsx` | Called, outcome not checked |

## 7.10 Disks

| Route | Who | Bench | In-process (S) | Web app calls it | Status |
| --- | --- | --- | --- | --- | --- |
| `GET /api/disks` | admin | `TestSmokeDiskOneMachineAtATime`: who uses the disk (runner/disks.go:226; disks_test.go:53, 78, 90); `TestRecoveryDiskOnALockedVolume` (recovery_test.go:428). The disk scenarios, and so all four routes, run only where the Docker host's kernel has nvme-tcp | none in httpapi; `TestNVMeServed` (cmd/tritond/nvme_test.go) | yes (`Disks.tsx`); vitest: `disks.test.tsx` | Called |
| `POST /api/disks` | admin | `TestSmokeNVMeKernel`, `TestSmokeDiskOneMachineAtATime` (runner/disks.go:103; disks_test.go:25) +3 more scenarios | none in httpapi; `TestNVMeServed` (cmd/tritond/nvme_test.go) | yes (`Disks.tsx`); vitest: `disks.test.tsx` | Called |
| `PUT /api/disks/{name}` | admin | `TestSmokeDiskOneMachineAtATime` (runner/disks.go:130; disks_test.go:47, 86) | none in httpapi; `TestNVMeServed` (cmd/tritond/nvme_test.go) | yes (`Disks.tsx`); vitest: `disks.test.tsx` | Called |
| `DELETE /api/disks/{name}` | admin | `TestSmokeDiskOneMachineAtATime`: 409 while in use (disks_test.go:71); else each disk's cleanup, an error only logged (runner/disks.go:116) | none in httpapi; `TestNVMeServed` (cmd/tritond/nvme_test.go) | yes (`Disks.tsx`); vitest: `disks.test.tsx` | Called |

## 7.11 Files (a volume)

| Route | Who | Bench | In-process (S) | Web app calls it | Status |
| --- | --- | --- | --- | --- | --- |
| `GET /api/files/{volume}` | admin | `TestSmokeWebAppUserRules`: 403 for a user (users_test.go:73); `TestBrowseListingsWebApp`, speed suite only, counts the names (runner/clients.go:198; runner/browse.go:108) | `TestNASWorkflow` (api_test.go), `TestPrivateVolumeRoutes` (api_test.go) +5 more | yes (`Files.tsx`, `MoveDialog.tsx`); vitest: `App.test.tsx`, `api.test.ts` +5 more | Called |
| `DELETE /api/files/{volume}` | admin | `TestSmokeTrashAndRestore` (runner/files.go:109; files_test.go:65, 105); `TestSmokePublicLinks` (links_test.go:222) | `TestTrashRoutes` (files_test.go), `TestNASWorkflow` (api_test.go) +6 more | yes (`Files.tsx`); vitest: `files.test.tsx`, `pages.test.tsx` | Called |
| `GET /api/files/{volume}/content` | admin | every smoke client's files are read back through it (runner/smoke.go:89, called at :70); `TestSmokeVolumeRenamed` (rename_test.go:132, 135); `TestRecoveryPrivateVolumeAfterARestart`: 403 `volume_locked` (recovery_test.go:164) +more; with a `Range` only in the speed suite (`TestBrowseThumbnailsWebApp`, browse_test.go:51) | `TestNASWorkflow` (api_test.go), `TestPrivateVolumeRoutes` (api_test.go) +9 more | yes (`Files.tsx`, `FileViewer.tsx`); vitest: `api.test.ts`, `files.test.tsx` +2 more | Called |
| `PUT /api/files/{volume}/content` | admin | `TestSmokeWebApp` (runner/clients.go:167; smoke_test.go:16); `TestSmokeTrashAndRestore`: `exists=fail` 409, `replace`, `keep` (runner/files.go:80; files_test.go:51, 54, 57) +more | `TestUploadAsks` (files_test.go), `TestNASWorkflow` (api_test.go) +19 more | yes (`uploads.ts`); vitest: `files.test.tsx` | Called |
| `POST /api/files/{volume}/mkdir` | admin | `TestSmokeWebApp` (runner/clients.go:156; smoke_test.go:16); `TestSmokeTrashAndRestore` (runner/files.go:68; files_test.go:42); the `TestBrowseAcross…` scenarios (runner/browse.go:214) +more | `TestNASWorkflow` (api_test.go), `TestAuditFileBrowser` (audit_test.go) +12 more | yes (`Files.tsx`); vitest: `files.test.tsx`, `pages.test.tsx` | Called |
| `POST /api/files/{volume}/move` | admin | none | `TestNASWorkflow` (api_test.go), `TestLinksInTheFileBrowser` (links_test.go) +1 more | yes (`Files.tsx`, `MoveDialog.tsx`); vitest: `files.test.tsx`, `pages.test.tsx` | Not called |
| `POST /api/files/{volume}/copy` | admin | `TestSmokeCopiesShareBlocks` (runner/copies.go:23; copies_test.go:59, 62); `TestSmokeCopyToVolume` (runner/copies.go:47; copies_test.go:142) | `TestCopyRoutes` (copies_test.go) | yes (`CopyDialog.tsx`); vitest: `files.test.tsx` | Called |
| `GET /api/copies` | admin | `TestSmokeCopyToVolume`: asked until the job is `done` (runner/copies.go:57; copies_test.go:146) | `TestCopyRoutes` (copies_test.go) | yes (`CopyDialog.tsx`); vitest: `files.test.tsx` | Called |
| `POST /api/copies/{id}/cancel` | admin | none | `TestCopyRoutes` (copies_test.go) | yes (`CopyDialog.tsx`); vitest: `files.test.tsx` | Not called |
| `POST /api/files/{volume}/restore` | admin | none | `TestSnapshots` (snapshots_test.go), `TestAuditFileBrowser` (audit_test.go) | yes (`Snapshots.tsx`); vitest: `snapshots.test.tsx` | Not called |
| `GET /api/files/{volume}/trash` | admin | `TestSmokeTrashAndRestore` (runner/files.go:125; files_test.go:71, 95, 130) | `TestTrashRoutes` (files_test.go), `TestUploadAsks` (files_test.go) +1 more | yes (`Trash.tsx`); vitest: `files.test.tsx` | Called |
| `DELETE /api/files/{volume}/trash` | admin | none: the runner has `EmptyTrash` (runner/files.go:151) and no scenario calls it | `TestTrashRoutes` (files_test.go), `TestHardLinksInTheFileBrowser` (links_test.go) +1 more | yes (`Trash.tsx`); vitest: `files.test.tsx` | Not called |
| `POST /api/files/{volume}/trash/{id}/restore` | admin | `TestSmokeTrashAndRestore` (runner/files.go:135; files_test.go:83, 86) | `TestTrashRoutes` (files_test.go) | yes (`Trash.tsx`); vitest: `files.test.tsx` | Called |
| `DELETE /api/files/{volume}/trash/{id}` | admin | none | `TestTrashRoutes` (files_test.go) | yes (`Trash.tsx`); vitest: `files.test.tsx` | Not called |
| `POST /api/files/{volume}/uploads` | admin | `TestSmokeUploadResumed` (runner/files.go:166; files_test.go:156, 194) | `TestUploadInPiecesRoutes` (files_test.go) | yes (`uploads.ts`); vitest: `files.test.tsx` | Called |
| `GET /api/files/{volume}/uploads/{id}` | admin | `TestSmokeUploadResumed`: how much the node has, and 404 once finished or cancelled (runner/files.go:173; files_test.go:189, 204, 337) | `TestUploadInPiecesRoutes` (files_test.go), `TestShareTrashAndUploads` (files_test.go) | yes (`uploads.ts`); vitest: `files.test.tsx` | Called |
| `PUT /api/files/{volume}/uploads/{id}` | admin | `TestSmokeUploadResumed`: pieces, 409 `offset`, a piece cut short (runner/files.go:182, 200; files_test.go:160, 163, 170 +2 more) | `TestUploadInPiecesRoutes` (files_test.go) | yes (`uploads.ts`); vitest: `files.test.tsx` | Called |
| `POST /api/files/{volume}/uploads/{id}/finish` | admin | `TestSmokeUploadResumed`: 409 `incomplete`, then placed (runner/files.go:217; files_test.go:166, 180) | `TestUploadInPiecesRoutes` (files_test.go) | yes (`uploads.ts`); vitest: `files.test.tsx` | Called |
| `DELETE /api/files/{volume}/uploads/{id}` | admin | `TestSmokeUploadResumed` (runner/files.go:223; files_test.go:201) | `TestUploadInPiecesRoutes` (files_test.go) | yes (`uploads.ts`); vitest: `files.test.tsx` | Called |
| `GET /api/files/{volume}/search` | admin | `TestSmokeSearchByName` (runner/files.go:241; files_test.go:289, 292, 295) | `TestSearchRoute` (files_test.go) | yes (`Files.tsx`); vitest: `files.test.tsx` | Called |
| `GET /api/files/{volume}/zip` | admin | `TestSmokeZipDownload`: a folder whole, and two named entries (runner/files.go:251; files_test.go:251, 260) | `TestZipRoute` (files_test.go) | yes (`Files.tsx`); vitest: `files.test.tsx` | Called |
| `GET /api/files/{volume}/thumbnail` | admin | `TestSmokeThumbnails`: sizes, and 404 `no_thumbnail` (runner/copies.go:78; copies_test.go:185, 187, 194 +1 more) | `TestThumbnailRoute` (thumbs_test.go) | yes (`Files.tsx`); vitest: `files.test.tsx` | Called |

## 7.12 Permissions and groups

| Route | Who | Bench | In-process (S) | Web app calls it | Status |
| --- | --- | --- | --- | --- | --- |
| `GET /api/files/{volume}/permissions` | admin | none | `TestPermissionsInTheFileBrowser` (permissions_test.go) | yes (`Permissions.tsx`); vitest: `permissions.test.tsx` | Not called |
| `PUT /api/files/{volume}/permissions` | admin | none | `TestPermissionsInTheFileBrowser` (permissions_test.go), `TestAuditFileBrowser` (audit_test.go) +2 more | yes (`Permissions.tsx`); vitest: `permissions.test.tsx` | Not called |
| `GET /api/groups` | admin | none | `TestPermissionsInTheFileBrowser` (permissions_test.go) | yes (`Permissions.tsx`, `Shares.tsx`); vitest: `locks.test.tsx`, `pages.test.tsx` +4 more | Not called |
| `POST /api/groups` | admin | none | `TestPermissionsInTheFileBrowser` (permissions_test.go) | yes (`Shares.tsx`); vitest: `permissions.test.tsx` | Not called |
| `PUT /api/groups/{name}` | admin | none | `TestPermissionsInTheFileBrowser` (permissions_test.go) | yes (`Shares.tsx`); vitest: `permissions.test.tsx` | Not called |
| `DELETE /api/groups/{name}` | admin | none | `TestPermissionsInTheFileBrowser` (permissions_test.go) | yes (`Shares.tsx`); vitest: `permissions.test.tsx` | Not called |

## 7.13 Keys and security

| Route | Who | Bench | In-process (S) | Web app calls it | Status |
| --- | --- | --- | --- | --- | --- |
| `GET /api/keys` | admin | `TestRecoveryLevels`: the slots' kinds (runner/levels.go:73; recovery_test.go:833); waits for a rotation (runner/levels.go:152; runner/losses.go:408, 416) | `TestNASWorkflow` (api_test.go) | yes (`KeySlots.tsx`); vitest: `App.test.tsx`, `pages.test.tsx` +1 more | Called |
| `POST /api/keys/recovery` | admin | `TestRecoveryLevels` (runner/losses.go:376; recovery_test.go:862); `TestRecoveryFromTheClouds`: the key later opens the imported pool (recovery_test.go:1000) | `TestNASWorkflow` (api_test.go), `TestSecurityRoutes` (api_test.go) +3 more | yes (`Auth.tsx`, `KeySlots.tsx`); vitest: `pages.test.tsx`, `security.test.tsx` | Called |
| `POST /api/keys/passphrase` | admin | none | `TestNASWorkflow` (api_test.go) | yes (`KeySlots.tsx`); vitest: `pages.test.tsx` | Not called |
| `DELETE /api/keys/slots/{id}` | admin | none | `TestNASWorkflow` (api_test.go) | yes (`KeySlots.tsx`); vitest: `pages.test.tsx` | Not called |
| `POST /api/keys/rotate` | admin | `TestRecoveryFromTheClouds` (runner/losses.go:411; recovery_test.go:1007) | `TestNASWorkflow` (api_test.go) | yes (`KeySlots.tsx`); vitest: `pages.test.tsx` | Called |
| `GET /api/security` | admin | `TestRecoveryLevels` (runner/levels.go:54; recovery_test.go:827, 869); `TestRecoveryFromTheClouds` (recovery_test.go:1042, 1074) | `TestSecurityRoutes` (api_test.go), `TestSecondStepUnlock` (secondstep_test.go) | yes (`App.tsx`, `Security.tsx`); vitest: `App.test.tsx`, `pages.test.tsx` +1 more | Called |
| `PUT /api/security` | admin | `TestRecoveryLevels`: refused before a recovery key is saved, then `network`, then `automatic` (runner/levels.go:45; recovery_test.go:859, 866, 958); `TestRecoveryFromTheClouds`: `admin` (recovery_test.go:1017) | `TestSecurityRoutes` (api_test.go), `TestSecondStepUnlock` (secondstep_test.go) | yes (`Auth.tsx`, `Security.tsx`); vitest: `App.test.tsx`, `security.test.tsx` | Called |
| `DELETE /api/security/imported` | admin | `TestRecoveryFromTheClouds` (recovery_test.go:1071) | `TestSecurityRoutes` (api_test.go) | yes (`Security.tsx`); vitest: `App.test.tsx` | Called |

## 7.14 Tang

| Route | Who | Bench | In-process (S) | Web app calls it | Status |
| --- | --- | --- | --- | --- | --- |
| `GET /api/tang` | admin | `TestRecoveryTangAfterARestart` (runner/tang.go:130; recovery_test.go:691); `TestRecoveryLevels` (recovery_test.go:854) | `TestTangRoutes` (api_test.go) | yes (`Tang.tsx`, `Volumes.tsx`); vitest: `App.test.tsx`, `pages.test.tsx` +2 more | Called |
| `POST /api/tang/check` | admin | `TestRecoveryTangAfterARestart` (runner/tang.go:110; recovery_test.go:681); `TestRecoveryLevels` (recovery_test.go:855) | `TestTangRoutes` (api_test.go) | yes (`Auth.tsx`, `Tang.tsx`); vitest: `security.test.tsx`, `tang.test.tsx` | Called |
| `POST /api/tang` | admin | the same two scenarios (runner/tang.go:117; recovery_test.go:681, 855) | `TestTangRoutes` (api_test.go) | yes (`Auth.tsx`, `Tang.tsx`); vitest: `security.test.tsx`, `tang.test.tsx` | Called |
| `POST /api/tang/{id}/trust` | admin | none | `TestTangRoutes` (api_test.go) | yes (`Tang.tsx`); vitest: `tang.test.tsx` | Not called |
| `DELETE /api/tang/{id}` | admin | none | `TestTangRoutes` (api_test.go) | yes (`Tang.tsx`); vitest: `tang.test.tsx` | Not called |
| `PUT /api/volumes/{name}/tang` | admin | `TestRecoveryTangAfterARestart` (runner/tang.go:124; recovery_test.go:686) | `TestTangRoutes` (api_test.go) | yes (`Tang.tsx`); vitest: `tang.test.tsx` | Called |

## 7.15 Alerts

| Route | Who | Bench | In-process (S) | Web app calls it | Status |
| --- | --- | --- | --- | --- | --- |
| `GET /api/alerts` | admin | none | `TestAlertRoutes` (api_test.go) | yes (`Alerts.tsx`); vitest: `alerts.test.tsx`, `pages.test.tsx` | Not called |
| `POST /api/alerts` | admin | the webhook of five loss scenarios and `TestRecoveryLevels` (runner/alerts.go:63; alerts_test.go:19; losses_test.go:388 +5 more) | `TestAlertRoutes` (api_test.go) | yes (`Alerts.tsx`); vitest: `alerts.test.tsx` | Called |
| `POST /api/alerts/test` | admin | the same scenarios: the test alert must reach the webhook (runner/alerts.go:105; alerts_test.go:28) | `TestAlertRoutes` (api_test.go) | yes (`Alerts.tsx`); vitest: `alerts.test.tsx` | Called |
| `PUT /api/alerts/{id}` | admin | none | `TestAlertRoutes` (api_test.go) | yes (`Alerts.tsx`); vitest: `alerts.test.tsx` | Not called |
| `DELETE /api/alerts/{id}` | admin | the same scenarios' cleanup; an error is only logged (runner/alerts.go:157; alerts_test.go:24) | `TestAlertRoutes` (api_test.go) | yes (`Alerts.tsx`); vitest: `alerts.test.tsx` | Called, outcome not checked |

## 7.16 Sign-in protection and second step

| Route | Who | Bench | In-process (S) | Web app calls it | Status |
| --- | --- | --- | --- | --- | --- |
| `GET /api/sign-in-protection` | admin | `TestSmokeSignInBlocksAnAddress` (runner/signins.go:208; signins_test.go:51, 87, 129); `TestSmokeSignInProtectsAnAccount` (signins_test.go:207) | `TestSignInProtectionAPI` (signins_test.go) | yes (`SignIns.tsx`); vitest: `pages.test.tsx`, `security.test.tsx` +1 more | Called |
| `POST /api/sign-in-protection/unblock` | admin | `TestSmokeSignInBlocksAnAddress`: an address (runner/signins.go:215; signins_test.go:109, 141); `TestSmokeSignInProtectsAnAccount`: a name (runner/signins.go:220; signins_test.go:219) | `TestSignInProtectionAPI` (signins_test.go) | yes (`SignIns.tsx`); vitest: `signins.test.tsx` | Called |
| `GET /api/settings/second-step` | admin | none | `TestSecondStepRoutes` (secondstep_test.go) | yes (`SecondStep.tsx`); vitest: `pages.test.tsx`, `secondstep.test.tsx` | Not called |
| `PUT /api/settings/second-step` | admin | `TestSmokeSecondStepRequired`: `everyone`, then `off` (runner/secondstep.go:141; secondstep_test.go:237, 274) | `TestSecondStepRoutes` (secondstep_test.go) | yes (`SecondStep.tsx`); vitest: `secondstep.test.tsx` | Called |

## 7.17 Locks

| Route | Who | Bench | In-process (S) | Web app calls it | Status |
| --- | --- | --- | --- | --- | --- |
| `GET /api/locks` | admin | `TestLossKilledMidUpload`: an NFS 4.2 lock is listed (runner/losses.go:311; losses_test.go:669) | `TestLocksList` (locks_test.go) | yes (`Shares.tsx`); vitest: `locks.test.tsx`, `pages.test.tsx` +3 more | Called |
| `POST /api/locks/release` | admin | none | `TestLocksList` (locks_test.go) | yes (`Shares.tsx`); vitest: `locks.test.tsx` | Not called |

## 7.18 Activity log

| Route | Who | Bench | In-process (S) | Web app calls it | Status |
| --- | --- | --- | --- | --- | --- |
| `GET /api/audit` | admin | `TestSmokeAuditLog`: `by`, `area`, `q` and `since`; 403 for a user (runner/audit.go:40; audit_test.go:54, 65, 106) | `TestAuditRoutes` (audit_test.go), `TestAuditFileBrowser` (audit_test.go) | yes (`Activity.tsx`); vitest: `App.test.tsx`, `activity.test.tsx` | Called |
| `GET /api/audit.csv` | admin | `TestSmokeAuditLog` (runner/audit.go:47; audit_test.go:75) | `TestAuditRoutes` (audit_test.go) | yes (`Activity.tsx`); vitest: `activity.test.tsx` | Called |

## 7.19 Other endpoints

These are not among the 187: `src/cmd/tritond/main.go` and `src/internal/webui` serve them.

| Route | Who | Bench | In-process (S) | Web app calls it | Status |
| --- | --- | --- | --- | --- | --- |
| `GET /metrics` on the API's port | bearer `TD_METRICS_TOKEN` | saved at the end of every run (runner/measure.go:103; main_test.go:44); `TestRecoverySyncedSmallWritesSurviveAKill` reads three write-log figures from it (runner/measure.go:131; recovery_test.go:268, 269, 335) | `TestMetricsEndpoints` (cmd/tritond/metrics_test.go): 401 without the token, then the metrics; `TestNASEndToEnd` (cmd/tritond/main_test.go): 404 with no token set | no | Called |
| `GET /healthz` | anyone | no scenario asks it; `run.sh` waits for the container's healthcheck, `tritond healthcheck`, which asks it (run.sh:88; compose.yaml:78) | `TestNASEndToEnd` (cmd/tritond/main_test.go) | no | Called |
| `GET /debug/pprof/…` and `GET /metrics` on `TD_DEBUG_LISTEN` | anyone who reaches that listener | none: the listener is off unless `E2E_DEBUG_LISTEN` is set (compose.yaml:72) | `TestMetricsEndpoints` (cmd/tritond/metrics_test.go) | no | Not called |
| `GET /l/{code}`, the page of a public link | anyone | `TestSmokePublicLinks`: 200, `text/html`, `X-Robots-Tag` (links_test.go:149) | `TestBuiltApplication` (webui/webui_test.go) | it is the web app's own page (`PublicLink.tsx`); vitest: `links.test.tsx` | Called |
| `GET /` and the web app's files | anyone | none | `TestBuiltApplication`, `TestPlaceholderWithoutBuild` (webui/webui_test.go) | it is the web app | Not called |
| any other path under `/api/`: 404 `not_found` (api.go:289) | anyone | none | `TestCSRFAndRouting` (api_test.go) | no | Not called |
| `/dav/{share}/…`, WebDAV on the same port | a share's user | the WebDAV clients (runner/clients.go:298); not an API route | `TestNASEndToEnd` (cmd/tritond/main_test.go) | no | Called |

## 7.20 Parameters and answers the bench never sends or sees

Each row is a route the bench does call. "Never" was checked by reading every body and query the runner and the scenarios send; an answer marked (unverified) is what the handler looks to give, not one confirmed by a test.

| Route | Never exercised from outside |
| --- | --- |
| Every route (the guard, `decode`, the error mapping) | 403 `csrf`: the bench always sends `X-TritonDrive: 1`. 400 for an unknown body field or a body over 1 MiB. Of the mapped errors, never provoked on any route: 409 `no_pool`, 507 `no_space`, 423 `in_use`, 409 `locked`, 403 `reauth`, 502 `unavailable`, 500 `internal`. 503 `node_locked` is seen on one route only (`GET /api/volumes`, recovery_test.go:909). |
| `GET /api/state` | Only `setup_needed`, `locked`, `level`, `unlock_error`, `pool` and `s3` are read. `sign_in` with an identity provider never appears: the bench has none. |
| `POST /api/setup` | 400 for a password the rules refuse; 409 once an administrator exists. |
| `POST /api/login` | 403 `sso_only`; 400 for a bad body. |
| `POST /api/login/setup` | A `pending` that is unknown or already used. |
| `POST /api/unlock` | `secret` (a recovery key or a passphrase); a wrong password (401 `denied`); an unlock by a user who is not an administrator; an unlock by someone with a second step. |
| `POST /api/me/password` | A new password the rules refuse. |
| `POST /api/me/second-step/start`, `…/confirm` | A wrong password at start; a wrong code at confirm. |
| `POST /api/me/second-step/off` | Success: only the 409 while a step is required is seen. A wrong password. |
| `POST /api/me/files/{share}/move` | A move that works: only the 403 on a read-only share is seen. |
| `/api/me/files/{share}…` | 404 for a share that is not the user's. `exists=` on `PUT …/content` (the share's uploads always leave it out). |
| `PUT /api/files/{volume}/content` | 409 `folder_exists`; 411 `length_required`; 404 for a missing folder; 507 `no_space` (no bench volume has a quota); 423 `in_use` for a file another protocol has locked. |
| `GET …/content` (a volume or a share) | `?inline=1`; `?snapshot=`. A `Range` on a share's route. On a volume's route a `Range` is sent only in the speed suite and only from byte 0 (`TestBrowseThumbnailsWebApp`, browse_test.go:51; runner/browse.go:198; runner/clients.go:222); a range that starts later is checked only on `/api/l/{code}/content` (links_test.go:107). 416 for a range past the end (unverified). |
| `GET /api/files/{volume}` | `?snapshot=`; 400 for a path that is a file. In the smoke suite an administrator never reads a listing: only the speed suite does. |
| `DELETE /api/files/{volume}?path=` | 400 for the root; 404 for a missing path; 423 for a file in use. |
| `/api/files/{volume}/uploads…` | `exists` of `replace` or `keep`, at the start or the finish (always `fail`); 409 `exists` or `folder_exists` at the finish; 413 `too_large` (a piece over 64 MiB); 400 for a piece past the file's size, or with no `offset`. |
| `GET …/search` | `more: true` (over 500 results); 400 without `q`; `?snapshot=`. |
| `GET /api/files/{volume}/zip` | `?snapshot=`; `NOT INCLUDED.txt`, for entries it could not read; 400 for a `name` with a slash. |
| `GET …/thumbnail` | `?snapshot=`. |
| `POST …/copy` | `?snapshot=` (a copy out of a snapshot); more than one of `sources`; 400 "Copies stay in the share" (a user naming a `volume`); 400 for a folder copied into itself. |
| `GET /api/copies` | A job that failed or was cancelled: only `done` is waited for. |
| `POST …/trash/{id}/restore` | 404 for an id not in the trash. |
| `POST /api/me/links` | `expires` at the making (only a change sets one). |
| `PATCH /api/me/links/{id}` | `password`, changed or removed; 400 for a change that names a `share`, `volume` or `path`; 404 for someone else's link. |
| `/api/l/{code}…` | 503 `link_unavailable` (a locked node or volume); `?inline=1`; on a link to a file, `…/files` (400) and a `path` other than `/` (404); the password's cookie ending at a restart or a new password. |
| `POST /api/accounts` | 409 for a taken name; 400 for missing settings. Only `s3` and `folder` accounts are added this way. |
| `POST /api/accounts/google`, `…/microsoft` and the two callbacks | The 400 before the client or app is set; `error` and `error_description` from the provider (a consent refused); a `state` that is unknown or used twice. |
| `PATCH /api/accounts/{name}` | A `quota` that is accepted (only `0`, refused, is sent); `daily_download`. |
| `GET /api/accounts/{name}/traffic` | `days` left out (30 days), or not a number (400); 404 for an unknown account. |
| `PUT /api/accounts/{name}/credentials` | On a Drive or OneDrive account: 400, they sign in again. |
| `POST /api/pool` | 409 for a second pool. |
| `POST /api/pool/accounts/{name}/drain` | `draining: false`; 409 when the volumes' protection needs the account. |
| `DELETE /api/pool/accounts/{name}` | Its refusals (409). |
| `POST /api/pool/scan`, `…/import` | An import with no `secret`, or a wrong one; 409 when the node has a pool already. |
| `POST /api/pool/scrub` | Both `deep` values are sent; nothing left out. |
| `POST /api/pool/rebalance` | 409 `no_pool`. |
| `POST /api/volumes` | `quota`; `description`; 409 for a taken name; 400 for an unknown profile. |
| `PATCH /api/volumes/{name}` | `quota`; `description`; `snapshots` (the policy: `hourly`, `daily`, `weekly`, `monthly`, `lock_days`); two fields in one request; 400 for an unknown profile or one the pool has too few accounts for; 409 for a taken name; 404. |
| `POST /api/volumes/{name}/open` | A wrong password (403); a call by a user who is not an administrator (the route lets any user in, api.go:197; the bench calls it as the administrator only). |
| `POST /api/volumes/{name}/lock` | 400 for a volume that is not private; a call by a user who is not an administrator (api.go:198). |
| `POST /api/volumes/{name}/private` | 409 for a volume that is private already. |
| `POST /api/users` | `admin: true`; 409 for a taken name; 400 for a password the rules refuse. |
| `POST /api/service/open` | 404 for a `share` the account has none of (unverified that the CSI driver's scenarios never name one). 401 `bad_token` is seen only as kubelet's `FailedMount` event. |
| `POST /api/shares` | `links` at the making; 409 for a taken name; 400 for a bad network or an unknown user. |
| `PUT /api/shares/{name}` | Every field but `links`: `access`, `path` and `volume` are sent as they were, and `nfs_clients`, `smb_no_caching` and `nfs_wait` never. 404. |
| `POST /api/disks`, `PUT /api/disks/{name}` | 409 for a taken name; 400 for a bad size. |
| `POST /api/keys/recovery`, `POST /api/keys/rotate` | A wrong password (403). |
| `PUT /api/security` | `also`, always empty; a level other than `network`, `automatic` or `admin`; a wrong password (403). |
| `POST /api/tang/check`, `POST /api/tang`, `PUT /api/volumes/{name}/tang` | 400 for a bad URL or a thumbprint that does not match; 403 for a wrong password; 409 for a server added twice; an empty `servers`, which takes Tang off a volume. |
| `POST /api/alerts`, `POST /api/alerts/test` | Every kind but a `webhook` with `format: json` (email, ntfy, Discord, Slack); `urgent_only`; a test of a destination not saved yet (no `id`); 400 from the checks; 502 when the destination cannot be reached. |
| `POST /api/sign-in-protection/unblock` | 400 with neither `address` nor `name`. |
| `PUT /api/settings/second-step` | `admins`; a wrong password. |
| `GET /api/audit`, `GET /api/audit.csv` | `until`, `before` (the next page) and `limit`; 400 for a bad filter; for the CSV, `by` and `area`. |
| `GET /api/locks` | Only an NFS 4.2 lock is looked for; WebDAV, SMB and kept locks in the list are never read. |

## 7.21 Routes nothing calls from outside

All 58, by feature, each with the in-process test that is its best cover (files are in `src/internal/adapter/httpapi/`).

Signing in and out
- `POST /api/logout`: `TestSessionFlow` (api_test.go)
- `GET /api/auth/oidc/start`: `TestSSOSignIn` (sso_test.go)
- `GET /api/auth/oidc/callback`: `TestSSOSignIn`, and `TestSSOCallbackChecks` for its refusals (sso_test.go)
- `GET /api/auth/link`: `TestLoginLinkRoute` (sso_test.go)

A user's own settings
- `GET /api/me/shares`: `TestUsersInTheWebApp` (users_test.go)
- `POST /api/me/share-password`: `TestSSOSignIn` (sso_test.go)
- `POST /api/me/smb-password`, `DELETE /api/me/smb-password`: `TestSMBAndNFS` (protocols_test.go)
- `GET /api/me/s3-keys`, `POST /api/me/s3-keys`, `DELETE /api/me/s3-keys/{key}`: `TestS3Keys` (protocols_test.go)
- `POST /api/me/second-step/recovery-codes`: `TestSecondStepRoutes` (secondstep_test.go)

A share's files
- `DELETE /api/me/files/{share}/trash`: `TestShareTrashAndUploads` (files_test.go)
- `POST /api/me/files/{share}/uploads`, `GET /api/me/files/{share}/uploads/{id}`, `PUT /api/me/files/{share}/uploads/{id}`, `POST /api/me/files/{share}/uploads/{id}/finish`: `TestShareTrashAndUploads` (files_test.go)
- `DELETE /api/me/files/{share}/uploads/{id}`: no test calls it; `TestUploadInPiecesRoutes` (files_test.go) cancels a volume's upload through the same handler
- `GET /api/me/files/{share}/zip`: `TestZipRoute` (files_test.go)

A volume's files
- `POST /api/files/{volume}/move`: `TestNASWorkflow` (api_test.go)
- `DELETE /api/files/{volume}/trash`, `DELETE /api/files/{volume}/trash/{id}`: `TestTrashRoutes` (files_test.go)
- `POST /api/copies/{id}/cancel`: `TestCopyRoutes` (copies_test.go)

Volume snapshots
- `GET /api/volumes/{name}/snapshots`, `POST /api/volumes/{name}/snapshots`, `DELETE /api/volumes/{name}/snapshots/{id}`, `POST /api/files/{volume}/restore`: `TestSnapshots` (snapshots_test.go)

Permissions and groups
- `GET /api/files/{volume}/permissions`, `PUT /api/files/{volume}/permissions`: `TestPermissionsInTheFileBrowser` (permissions_test.go)
- `GET /api/groups`, `POST /api/groups`, `PUT /api/groups/{name}`, `DELETE /api/groups/{name}`: `TestPermissionsInTheFileBrowser` (permissions_test.go)

Public links
- `GET /api/l/{code}/thumbnail`, `DELETE /api/links/{id}`, `GET /api/settings/links`: `TestPublicLinkRoutes` (publiclinks_test.go)

Accounts
- `GET /api/providers`, `POST /api/accounts/test`: `TestNASWorkflow` (api_test.go)
- `DELETE /api/accounts/{name}`: `TestNASWorkflow` (api_test.go), which sees only its 409
- `POST /api/accounts/{name}/speedtest`, `GET /api/performance`: `TestSpeedTestAndPerformance` (performance_test.go)
- `GET /api/settings/google`: `TestGoogleSignInRedirects` (api_test.go)
- `GET /api/settings/microsoft`: `TestMicrosoftSignInRedirects` (api_test.go)

Pool
- `PATCH /api/pool`: `TestRenamePoolRoute` (pool_test.go)
- `GET /api/profiles`: `TestNASWorkflow` (api_test.go)

Users and service accounts
- `PATCH /api/users/{name}`: `TestNASWorkflow` (api_test.go)
- `DELETE /api/users/{name}/smb-password`: `TestSMBAndNFS` (protocols_test.go)
- `GET /api/users/{name}/s3-keys`, `DELETE /api/users/{name}/s3-keys/{key}`: `TestS3Keys` (protocols_test.go)
- `GET /api/service/shares`: `TestServiceAccountRoutes` (api_test.go)

Keys
- `POST /api/keys/passphrase`, `DELETE /api/keys/slots/{id}`: `TestNASWorkflow` (api_test.go)

Tang
- `POST /api/tang/{id}/trust`, `DELETE /api/tang/{id}`: `TestTangRoutes` (api_test.go)

Alerts
- `GET /api/alerts`, `PUT /api/alerts/{id}`: `TestAlertRoutes` (api_test.go)

Second step
- `GET /api/settings/second-step`: `TestSecondStepRoutes` (secondstep_test.go)

Locks
- `POST /api/locks/release`: `TestLocksList` (locks_test.go)

Called, but with nothing checked (cleanups): `DELETE /api/users/{name}`, `DELETE /api/shares/{name}`, `DELETE /api/volumes/{name}`, `DELETE /api/pool/rebalance`, `DELETE /api/alerts/{id}`. `TestNASWorkflow` (api_test.go) covers the first four in process and `TestAlertRoutes` (api_test.go) the last.
