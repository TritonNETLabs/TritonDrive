# 2026-12-05 — A CSI driver for Kubernetes

Service accounts (ADR-0046) gave a Kubernetes cluster a token that opens a
private volume, and NFS clients that wait while it is locked. This adds
what sends the token: TritonDrive's CSI driver, which mounts a share as a
pod's volume and opens its private volume when kubelet asks, at the pod's
start and again while it runs. ADR-0047 records the design.

## What was found

- **Kubelet reads the Secret again for every call**, remounts included:
  `csiMountMgr.SetUpAt` fetches `nodePublishSecretRef` each time, and
  since kubernetes/kubernetes#121271 a remount that fails leaves the pod's
  mount alone. So the driver keeps no token: with `requiresRepublish`,
  kubelet's own calls reopen the volume after a restart.
- **Kubelet calls at each of its syncs of the pod**, 60 to 90 seconds
  apart, and a few times as the pod starts. The bench measured 1 min 26 s
  and 1 min 18 s.
- **Nothing in that path looks at the mount before calling the driver**,
  so a mount whose volume is locked does not hold kubelet up. The driver
  must not either: it reads the mount table rather than stat the target,
  and offers no volume statistics, which would mean statting the share
  each time kubelet asks. `fsGroupPolicy: None` keeps kubelet from
  walking it to change owners.
- **csi-sanity tests the controller service whatever the driver says**,
  and needs one to make a volume for "should remove target path". A
  node-only driver runs its identity and node tests: ten of them.

## What was built

- `src/cmd/tritondrive-csi`, a Go module of its own: `driver.Driver` with
  the identity and node services; `open` (`POST /api/service/open`, a
  private CA from the Secret's `ca.crt`, no redirects followed); `System`,
  mounting with `mount -t nfs` and unmounting with `umount`, then
  `umount -f -l` after 30 seconds.
- The image target `csi` (Debian 13 with nfs-common); `make csi-test`, in
  `make check`.
- `deployments/kubernetes/tritondrive-csi.yaml` (the CSIDriver, with
  `requiresRepublish`, and a DaemonSet with the node registrar and the
  liveness probe) and `example.yaml` (a Secret, PersistentVolume, claim
  and Deployment).
- The bench's k8s suite: `run.sh k8s`, kind and Docker's command line in
  the client, the driver's image built by compose, and
  `TestK8sPodThroughARestart` and `TestK8sTokenRefused`.

## Checked

- The driver's tests with the race detector, csi-sanity's 10 identity and
  node tests among them.
- `20261204-132103-k8s`: 2 of 2. A pod read the 10 files written through
  the web app and wrote one the web app read back. After TritonDrive was
  killed and started again, kubelet's next call opened the volume 68 s
  after the restart, with nobody signing in; the pod's write, waiting
  since the restart, was done 3.8 s later, every file read right, and the
  pod never restarted. Pods with a token TritonDrive never made, or one
  replaced, stayed pending with `FailedMount` saying the token was
  refused; the new token in the Secret, the second started 4 s later.
- Not done: volumes a StorageClass makes; Tang.
