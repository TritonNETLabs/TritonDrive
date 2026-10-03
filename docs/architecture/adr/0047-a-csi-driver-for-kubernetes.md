# ADR-0047: A CSI driver for Kubernetes

**Status:** Accepted — 2026-12-05. Builds on ADR-0046: TritonDrive's
shares as Kubernetes volumes, their private volumes opened with a service
account's token when kubelet mounts them, and again while pods use them.
Adds L3-R20.

## Context

ADR-0046 gave unattended clients a service account, whose token opens the
private volumes of its shares, and NFS clients that wait while a volume is
locked rather than fail. Something must still send the token: at first
mount, and after every restart of TritonDrive, which locks the volume
again. For Kubernetes that is a CSI driver -- a pod kubelet runs on each
node, which kubelet calls to mount a volume for a pod, handing it the
volume's Secret.

A pod's volume should not depend on a pod of its own staying up to hold
the volume open, nor on the token being kept anywhere but the cluster's
Secret.

## Decision

- **`tritondrive-csi`, a node plugin** (`src/cmd/tritondrive-csi`, a Go
  module of its own, so gRPC and the CSI libraries stay out of the
  daemon's; image target `csi`; `deployments/kubernetes`). Its name is
  `csi.tritondrive`. It has the identity and node services, and no
  controller: volumes are made by hand -- the volume, share and service
  account in TritonDrive, then a PersistentVolume naming TritonDrive's
  address (`url`), the share (`share`), optionally the NFS server
  (`server`), and a Secret (`nodePublishSecretRef`) with the token (`token`)
  and, for a private authority's certificate, `ca.crt`.
- **NodePublishVolume opens, then mounts.** It calls `POST
  /api/service/open` with `{"share"}` and the token, then mounts
  `server:/share` over NFS 4.2 (`nfsvers=4.2` unless the PV's
  `mountOptions` name a version) at kubelet's target path. Each pod gets
  its own mount -- Linux shares one NFS client among them -- and no
  staging: nothing is kept per node. A refusal is the call's error, which
  kubelet shows as the pod's `FailedMount` event: `Unauthenticated` for a
  wrong or replaced token, `FailedPrecondition` for a volume the account
  holds no key to yet, `NotFound` for a share it is not a member of,
  `Unavailable` when TritonDrive is out of reach.
- **Kubelet calls again while the pod runs** (`requiresRepublish: true`):
  at each of its syncs of the pod, every 60 to 90 seconds, reading the
  Secret again each time. Each call opens the volume, and leaves a mount
  in place as it is. After TritonDrive restarts, the next call opens the
  volume; meanwhile the share's NFS clients wait (ADR-0046), so a pod's
  reads and writes stall rather than fail. The driver keeps no token.
- **Nothing looks at a mount that may be waiting.** Whether a target is
  mounted is read from `/proc/self/mountinfo`, not by a stat that would
  wait for the volume; the driver offers no volume statistics, which
  would mean statting the share each time kubelet asks; `fsGroupPolicy: None`, so
  kubelet changes no owners -- the share's NFS clients act as the service
  account. Unmounting tries `umount` for 30 seconds, then detaches it
  (`umount -f -l`): the pod has stopped.
- **A token goes only to the address the volume names**: redirects are not
  followed. Over `http`, the driver warns in its log: the token crosses
  the network every minute.

## Consequences

- **A pod's volume opens with no one signing in**, at its first mount and
  within about a minute and a half of each restart of TritonDrive; then
  waiting NFS clients go on within 15 seconds (ADR-0046).
- **A replaced token stops the volume's new pods at once**, and running
  ones at the next restart of TritonDrive; putting the new token in the
  Secret is enough -- kubelet's next try reads it.
- **The token is on every node a pod using it runs on**, in kubelet's
  hands and the driver's, for as long as a call lasts. Kubernetes RBAC on
  the Secret's namespace is what guards it.
- **Volumes are made by hand.** A StorageClass that makes them would need
  an administrator's credential in the cluster; not done.
- On the bench (`20261204-132103-k8s`, Kubernetes 1.37 on kind): kubelet
  called the driver three times within two seconds as the pod started,
  then 1 min 26 s and 1 min 18 s apart, each call opening the volume with
  the Secret's token. TritonDrive killed and started again, the volume
  locked: kubelet's next call opened it 68 s after the restart, and the
  pod's write, waiting since, was done 3.8 s later; the pod read all 10
  files right and never restarted. Pods with a token TritonDrive never
  made, or one since replaced, stayed pending, `FailedMount` saying the
  token was refused; given the new token, the second started 4 s later.
- Tests: the driver's `TestPublish`, `TestPublishRefused`,
  `TestPublishArguments`, `TestPrivateCA`, `TestRedirect`,
  `TestMountTable`, and csi-sanity's identity and node tests
  (`TestSanity`); the bench's k8s suite, `TestK8sPodThroughARestart` and
  `TestK8sTokenRefused`.
