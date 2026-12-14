# 2026-12-14 — The image with Samba trusted no HTTPS server

A node switched from `0.1.6` to `0.1.6-smb` could no longer sign anyone in:
"Couldn't read authentik's sign-in settings ... x509: certificate signed by
unknown authority".

## What happened

The default image is distroless, which has the public CAs. The image with
Samba (ADR-0020) is Debian slim, and installs Samba with
`--no-install-recommends`, so `ca-certificates` never came in: the image
had no `/etc/ssl/certs` at all. Every HTTPS call tritond made failed --
the identity provider, the cloud accounts, token refreshes, alerts. The
stage has never installed `ca-certificates` itself.

Nothing caught it. The bench runs the image with Samba, but every bench
container trusts cloudsim's CA through `SSL_CERT_DIR`, which hid the
missing system CAs. CI's smoke test of the image makes no HTTPS call.

## What changed

- `build/docker/Dockerfile`: the `runtime-smb` stage installs
  `ca-certificates`.
- `ci.yml`: both images' smoke tests copy
  `/etc/ssl/certs/ca-certificates.crt` out of the running container and
  check it holds more than 100 certificates. `docker cp` works on the
  distroless image too, which has no shell.

## Tests

- The new check, by hand: the fixed images hold 148 (`-smb`) and 150
  certificates; the old image with Samba has no file, and fails it.
- tritond itself, with Google as the identity provider: the old image
  with Samba sends the sign-in back with the same x509 error; the fixed
  one sends it on to Google's sign-in page.

## Note

Until a fixed `-smb` image is out, a node on the old one can be given the
host's CAs: a read-only `hostPath` of `/etc/ssl/certs` mounted at
`/etc/ssl/certs`.
