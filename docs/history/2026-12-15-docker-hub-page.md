# 2026-12-15: Docker Hub's page, and the plan for later

## Why

Docker Hub showed the image with its one-line summary and an empty page.
Pushing images never sets the page, and nobody had written one. People who
find TritonDrive there had nothing to go on.

## What changed

- **A page for Docker Hub**, `build/docker/dockerhub.md`: what TritonDrive
  is in a few lines, how to run it, which tag to pick, and links to the
  README, the operations guide, the release notes and issues on GitHub.
  It doesn't repeat the README. Badges show the newest release, whether
  the tests pass, the image's size and its pulls.
- **Each release sends it**, with its number and date filled in, and the
  one-line summary: `build/docker/dockerhub-page.sh`, run last by the
  release job. It uses the secret `DOCKERHUB_DESCRIPTION_TOKEN`, or
  `DOCKERHUB_TOKEN` if that isn't set. If Docker Hub refuses, the release
  still stands and the run's summary says so.
- **The plan for later**, `docs/architecture/planned.md`: links made over
  SMB (F), NFSv4.0 (G) and NFS with Kerberos (H, deferred for its size),
  with the choices made so far and what was found while planning, and what
  was left out on purpose. `AGENTS.md` and `layer3.md` point to it.

## Choices

- **Our own script, not a published GitHub Action.** Sending the page is
  two requests. The releasing guide says only the repository's own steps
  see the Docker Hub token, and an action would be one more party holding
  it.
- **The page and the summary live in the repository.** Edits on
  hub.docker.com are overwritten by the next release.
- **A separate token is optional.** Changing the page needs a token with
  Read, Write and Delete access, more than pushing needs. One token with
  that access can do both.

## Tests

- The script was run in Docker against a stand-in for Docker Hub: the page
  it sends, with the version and date filled in, the summary, the sign-in,
  and what it says when the sign-in or the change is refused.
- The page's links and badges were checked to load.
- shellcheck finds nothing in the script. actionlint finds nothing in the
  new step; its one note is about the existing *Work out the image names*
  step, where shellcheck takes `OWNER`, set in the step's `env`, for a
  misspelling of `owner`.
- Not tested: the real Docker Hub. The first release on `master` will show
  whether it takes the page, and whether it shows the badges.
