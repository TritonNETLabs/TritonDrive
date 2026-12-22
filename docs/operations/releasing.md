# Releasing: versions and images

Every push to `master` that passes the tests is a release. The *Test and
release* workflow (`.github/workflows/ci.yml`) tests it, builds the
images, gives it the next version number, publishes the images, and makes
a GitHub release. Nobody tags anything by hand.

## What a push to master does

1. **The version.** The next number after the newest tag, as below.
2. **Tests and builds**, all in Docker, all at once:
   - Go: the format check and vet; the race-enabled unit tests, in four
     parts (`make test-part`); the file tests with the write log; the CSI
     driver;
   - the FUSE, SMB and NFS share tests, and disks over NVMe/TCP, with
     Linux's own clients. A test that skips itself fails them, and the bench;
   - the web app's type-check, tests and build;
   - the end-to-end bench's **smoke and files suites**: TritonDrive against
     simulated clouds, used through every client, and files used over several
     protocols at once (`test/e2e/README.md`);
   - the two **images**, each for **linux/amd64 and linux/arm64**: the
     default one, and the one with Samba for SMB shares (ADR-0020), whose
     tags end in `-smb`. Each is started and smoke-tested: `/healthz`, the
     API, the embedded web app, the SFTP banner and the health check; for
     the SMB image, that SMB and NFS answer and the shares are mounted.
3. **Publishing**, only if everything above passed, from the images'
   build cache:
   - to GitHub's registry, `ghcr.io/tritonnetlabs/tritondrive`, always;
   - to Docker Hub, `tritonnetlabs/tritondrive`, once its secrets are set.
4. **A GitHub release** `v0.1.4` on the commit, with the image names and
   the changes since the last release.
5. **Docker Hub's page** for the image, with the new version (see
   [Docker Hub's page](#docker-hubs-page)).

If any test fails, nothing is published and no number is used.

Pull requests run the same tests and builds and publish nothing. Running
the workflow by hand on `master` (*Actions → Test and release → Run
workflow*) makes a release of the same commit again, under the next
number.

## Version numbers

Versions are `MAJOR.MINOR.PATCH`. The top of `.github/workflows/ci.yml`
sets the first two:

```yaml
env:
  VERSION_MAJOR: "0"
  VERSION_MINOR: "1"
```

Each release takes the newest tag `v0.1.*` and adds one to the patch:
`0.1.0`, `0.1.1`, `0.1.2`, ... To start a new minor or major version,
change these two numbers in the same push. The patch starts again at 0:
change `VERSION_MINOR` to `"2"` and the next release is `0.2.0`.

| Release | Image tags |
| --- | --- |
| `0.1.4` | `0.1.4`, `0.1`, `latest`, `sha-<commit>` (no `0` before 1.0) |
| `1.2.0` | `1.2.0`, `1.2`, `1`, `latest`, `sha-<commit>` |
| a pull request | built and tested, not published |

The SMB image gets each of these with `-smb` appended (`0.1.4-smb`,
`latest-smb`, ...). Published images carry OCI labels, build provenance and
an SBOM. `tritond version` prints the version; builds that are not
releases say `0.1.5-dev.<commit>`.

## One-time setup

### GitHub's registry

Nothing to set up: the workflow publishes with its own token. After the
first release:

1. Open the organisation's *Packages* tab, then `tritondrive`, then
   *Package settings*.
2. Under *Danger zone*, *Change visibility* to **Public**, so anyone can
   pull it without signing in. (New packages in an organisation start
   private.)
3. Check *Manage Actions access* lists the TritonDrive repository with
   *Write*. The first push adds it.

The image's labels link it to the repository, so it shows under
*Packages* on the repository's page.

### Docker Hub

1. **An organisation or account.** The image is `tritonnetlabs/tritondrive`,
   so Docker Hub needs an organisation (or user) called `tritonnetlabs`.
   Create the `tritondrive` repository there, public, and set its
   description; otherwise the first push creates it.
2. **An access token.** On hub.docker.com: *Account settings → Personal
   access tokens → Generate new token*, with *Read & Write* access. For an
   organisation, the account must be a member allowed to push to the
   repository (or use an organisation access token).
3. **GitHub secrets.** In the repository, or in the organisation for all
   its repositories: *Settings → Secrets and variables → Actions → New
   secret*:
   - `DOCKERHUB_USERNAME` — the Docker Hub user name the token belongs to
   - `DOCKERHUB_TOKEN` — the access token (never the password)
4. **Another image name (optional).** The Docker Hub image is
   `<GitHub owner>/tritondrive` in lower case. To publish under another
   name, add a repository **variable** (the *Variables* tab)
   `DOCKERHUB_IMAGE`, such as `someone/tritondrive`.

With the GitHub CLI:

```bash
gh secret set DOCKERHUB_USERNAME --repo TritonNETLabs/TritonDrive
gh secret set DOCKERHUB_TOKEN --repo TritonNETLabs/TritonDrive
```

Until the secrets are set, releases go to GitHub's registry only, and the
run's summary says so.

### Docker Hub's page

Docker Hub shows the image with a one-line summary and a page, its
*Overview*. Pushing images changes neither. The release sets both, last,
with `build/docker/dockerhub-page.sh`:

- **The page** is `build/docker/dockerhub.md`: what TritonDrive is, how to
  run it, which tag to pick, and links to the rest on GitHub. It isn't the
  README, which is too long for Docker Hub and whose links only work on
  GitHub, so links in it must be full addresses. The release fills in
  `{{VERSION}}`, `{{MINOR}}` and `{{DATE}}`; anything else in double braces
  stops it. Badges at the top show the newest release, whether the tests
  pass, the image's size and its pulls as they are now.
- **The one-line summary** is in the script, at most 100 bytes.

Edit them there, not on hub.docker.com: the next release overwrites both.

Changing them needs more than pushing does: a personal access token with
**Read, Write, Delete** access, from an account that is an administrator of
the repository on Docker Hub. The release uses the secret
`DOCKERHUB_DESCRIPTION_TOKEN` if it is set, and `DOCKERHUB_TOKEN`
otherwise, so one token with that access can do both. If Docker Hub refuses,
the images and the release are already out: the run's summary says the
page wasn't updated, and the step *Update the Docker Hub page* says why.

To send the page by hand, type the token when asked, so it stays out of
your shell's history:

```bash
read -rsp 'Docker Hub token: ' HUB_TOKEN && export HUB_TOKEN
HUB_USER=you HUB_IMAGE=tritonnetlabs/tritondrive VERSION=0.1.9 MINOR=0.1 \
  bash build/docker/dockerhub-page.sh
```

### Tags and releases

The workflow makes tags and releases with its own token. If the repository
has rules that protect tags (*Settings → Rules*), let GitHub Actions
create `v*` tags.

## Using the published image

```bash
docker run -d --name tritondrive -p 8080:8080 -p 2222:2222 -p 9000:9000 \
  -e TD_PUBLIC_URL=http://nas.local:8080 \
  -v tritondrive:/var/lib/tritondrive \
  tritonnetlabs/tritondrive:latest
```

Or the same from GitHub's registry: `ghcr.io/tritonnetlabs/tritondrive:latest`.
In `deployments/compose.yaml`, set `image:` to either and remove the
`build:` section. Docker picks the right architecture (x86-64, or arm64
such as a Raspberry Pi 4/5 or an ARM NAS) by itself. Pin a version, such
as `0.1.4`, to choose when to upgrade.

## The longer bench suites

The *Weekly long tests* workflow (`.github/workflows/bench.yml`) runs the
bench's other suites at once, every Saturday at 14:00 UTC, and when run by
hand (*Actions → Weekly long tests → Run workflow*, one suite or all): the
pool's space, losses and recovery, a lost machine, the CSI driver in a kind
cluster, and the drivers against cloudsim. Each suite's report is kept
with its run for 30 days, without `bench.json`, which holds the bench's
passwords. They don't block
releases. The speed suite needs a quiet machine of its own, so it isn't
run there.

GitHub turns scheduled workflows off after 60 days without a push; any
push turns them back on.

## Keeping the workflow safe

- Actions are pinned to full commit SHAs, with the version in a comment;
  update them deliberately (Dependabot can do this for `github-actions`).
- The token is read-only, except in the job that releases: it may write
  tags and releases (`contents: write`) and packages (`packages: write`).
  Checkouts don't keep credentials.
- The Docker Hub tokens are used only by the login step and by the
  repository's own script that updates Docker Hub's page, and only on
  `master`. A pull request can't publish.
