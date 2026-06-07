# Releasing: images on Docker Hub

`.github/workflows/ci.yml` builds, tests and publishes two images: the
default one, and the one with Samba for SMB shares (ADR-0020), whose tags
end in `-smb` (`edge-smb`, `1.4.2-smb`, `latest-smb`, ...). On every push
and pull request it runs the Go tests, the FUSE and SMB tests, the web
tests, then builds both runtime images for **linux/amd64 and linux/arm64**
(the SMB image under QEMU for arm64) and smoke-tests them: `/healthz`, the
API, the embedded web app, the SFTP banner and the image's health check;
for the SMB image, that SMB and NFS answer and the shares are mounted. It
**publishes** only when both are true:

- the run is for `master` or a version tag `v1.2.3`, and
- the Docker Hub secrets below are set.

Pull requests, including from forks (which never see secrets), build and
test the image without publishing. If any test fails, nothing is published.

| Pushed | Image tags |
| --- | --- |
| a commit to `master` | `edge`, `sha-<commit>` |
| tag `v1.4.2` | `1.4.2`, `1.4`, `1`, `latest`, `sha-<commit>` |
| tag `v0.3.0` | `0.3.0`, `0.3`, `latest`, `sha-<commit>` (no `0`) |
| tag `v2.0.0-rc.1` | `2.0.0-rc.1`, `sha-<commit>` (pre-releases never become `latest`) |

The SMB image gets each of these with `-smb` appended.

Published images carry OCI labels, build provenance and an SBOM.

## One-time setup

1. **Docker Hub access token.** On hub.docker.com: *Account settings →
   Personal access tokens → Generate new token*, with *Read & Write* access.
   (Docker Hub creates the repository on the first push; create it first if
   you want to set its description or make it an organisation repository.)
2. **GitHub secrets.** In the GitHub repository: *Settings → Secrets and
   variables → Actions → New repository secret*:
   - `DOCKERHUB_USERNAME` — your Docker Hub user name
   - `DOCKERHUB_TOKEN` — the access token (never your password)
3. **Image name (optional).** By default the image is
   `<DOCKERHUB_USERNAME>/tritondrive`. To publish elsewhere, for example to an
   organisation, add a repository **variable** (the *Variables* tab)
   `DOCKERHUB_IMAGE`, such as `tritonnet/tritondrive`.

With the GitHub CLI the same is:

```bash
gh secret set DOCKERHUB_USERNAME
gh secret set DOCKERHUB_TOKEN
gh variable set DOCKERHUB_IMAGE --body tritonnet/tritondrive   # optional
```

## Cut a release

```bash
git tag -a v0.1.0 -m "TritonDrive 0.1.0"
git push origin v0.1.0
```

The *ci* run for the tag publishes `0.1.0`, `0.1` and `latest`; its summary
lists the tags and the image digest. To publish `edge` again without a new
commit, run the workflow by hand (*Actions → ci → Run workflow* on `master`).

## Using the published image

```bash
docker run -d --name tritondrive -p 8080:8080 -p 2222:2222 \
  -e TD_PUBLIC_URL=http://nas.local:8080 \
  -v tritondrive:/var/lib/tritondrive \
  <user>/tritondrive:latest
```

Or set `image: <user>/tritondrive:latest` in `deployments/compose.yaml` and
remove its `build:` section. Docker picks the right architecture (x86-64,
or arm64 such as a Raspberry Pi 4/5 or an ARM NAS) automatically.

## Keeping the workflow safe

- Actions are pinned to full commit SHAs, with the version in a comment;
  update them deliberately (Dependabot can do this for `github-actions`).
- The workflow token is read-only (`permissions: contents: read`), and
  checkouts do not keep credentials.
- The Docker Hub token is only used by the login step, and only on `master`
  and tags; a pull request cannot publish.
