# The end-to-end bench

TritonDrive tested the way people use it: real clients over every protocol
it serves, a TritonDrive container built from this checkout, and simulated
cloud accounts. [PLAN.md](PLAN.md) is the design and what comes next.

## Run it

Docker is all it needs. From the repository root:

```bash
make e2e-smoke            # or: sh test/e2e/run.sh smoke
```

`run.sh` builds the images, starts cloudsim and TritonDrive on fresh
volumes, runs the scenarios from the client container, and writes the report
to `test/e2e/reports/<time>-<suite>/`:

- `summary.md`: each scenario, passed or failed, with its times and speeds,
  how long its files took to read whole through the web app, and what each
  cloud account answered
- `results.json`: the same, for tools
- `logs/`: the runner's, TritonDrive's and cloudsim's output
- `bench.json`: the run's generated passwords and keys, kept nowhere else.
  Reports are not committed.

Speeds are for comparing runs on one machine, not production figures: every
container shares one Docker host.

Options:

```bash
E2E_PATTERN=NFS sh test/e2e/run.sh        # only scenarios matching NFS
E2E_KEEP=1 sh test/e2e/run.sh             # leave the bench running afterwards
E2E_SUBNET=10.99.0.0/24 sh test/e2e/run.sh  # if 172.30.231.0/24 is taken
```

With the bench left running, `docker compose -f test/e2e/compose.yaml exec
cloudsim cloudsim accounts` lists the cloud accounts, and `cloudsim set s3-2
latency=500ms jitter=100ms` slows one down (`all` for every account).

## What runs

| Container | What it is |
| --- | --- |
| `tritond` | The `runtime-smb` image built from this checkout: SMB, NFS (4.2, 4.1, 3), WebDAV, SFTP, S3 and the web app, on a fresh data volume |
| `cloudsim` | The simulated accounts of a topology (`topologies/`): S3 accounts on an embedded versitygw, objects as plain files; disk accounts as folders on a volume TritonDrive mounts too; a control API on 9101 |
| `client` | Debian with the kernel's SMB and NFS clients, smbclient, curl, OpenSSH's sftp, the AWS CLI, rclone, fio; privileged, for mounts. It runs the scenarios with Go |

The runner sets TritonDrive up through its API, as an administrator would:
every cloudsim account, a pool over all of them, a volume with the `parity`
profile, a share user with an SMB password and an S3 key, and a share they
may write, which NFS clients on the bench network may use too.

## The scenarios

`scenarios/` holds them, as Go tests with literal names.

**Smoke** (`smoke_test.go`): each client writes the same files -- 4 MiB,
1 MiB, twenty of 16 KiB, an empty one, and one whose name has a space --
reads them back, and every byte is checked. The web app's API reads them
too, so they are known to be in TritonDrive and not only in the client's
cache. Mounts are unmounted between writing and reading.

| Scenario | Client |
| --- | --- |
| `TestSmokeWebApp` | The web app's file API |
| `TestSmokeWebDAVCurl` | curl: MKCOL, PUT, GET |
| `TestSmokeSFTPOpenSSH` | OpenSSH's sftp |
| `TestSmokeSMBKernel` | `mount -t cifs`, SMB 3.1.1, encrypted |
| `TestSmokeSMBClient` | smbclient, encrypted |
| `TestSmokeNFS42Kernel`, `TestSmokeNFS41Kernel`, `TestSmokeNFS3Kernel` | `mount -t nfs` at each version |
| `TestSmokeS3AWSCLI` | The AWS CLI |
| `TestSmokeS3Rclone` | rclone's S3 backend |
| `TestSmokeDataReachesTheClouds` | Once nothing waits to go up, every account holds data |

## Layout

```
test/e2e/
  PLAN.md, README.md
  go.mod             the bench's own module: it never imports TritonDrive's code
  compose.yaml       tritond, cloudsim, client
  run.sh             one run, start to report
  topologies/        cloud account topologies
  cloudsim/          the simulator (package and Dockerfile)
  cmd/cloudsim/      its server and command
  client/            the client image
  runner/            bootstrap, client drivers, checks, the report
  scenarios/         the scenarios
  reports/           run output (not committed)
```

## Developing it

cloudsim's own tests, and a build of everything, run without a bench:

```bash
docker compose -f build/docker/compose.test.yaml run --rm -w /src/test/e2e test \
  sh -c 'go vet ./... && go test -race ./cloudsim/'
```
