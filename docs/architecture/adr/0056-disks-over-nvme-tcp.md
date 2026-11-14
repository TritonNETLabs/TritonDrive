# ADR-0056: Disks over NVMe/TCP

**Status:** Accepted — 2026-12-07. Adds a block protocol beside the file
protocols (ADR-0020, ADR-0032): disks kept in volumes (Layer 3), served
by a new adapter (`adapter/nvme`, Layer 4). Builds on the write log
(ADR-0054) and private volumes (ADR-0045).

## Context

Every protocol so far serves files. Some software wants a disk of its
own instead: a database that refuses a network share, a host for virtual
machines' images, Docker's own storage, a Kubernetes node's local
volumes. It formats the disk with its own file system and mounts it as
if it were inside the machine.

Linux has an NVMe/TCP client in its kernel since 5.0, and `nvme-cli` in
every distribution to connect it. A disk reached that way is a plain
`/dev/nvme1n1`. NVMe/TCP is a much smaller protocol than iSCSI: a few
PDU types over one TCP connection per queue, and the NVMe commands a
local SSD takes.

## Decision

**A disk is a run of 4 KiB sectors kept in a volume as pieces, which one
machine at a time uses over NVMe/TCP. Machines are allowed by their NVMe
name and address.**

- **Pieces.** A disk is a folder in its volume's hidden disk area,
  `.tritondrive-disks` -- as the upload area, no path over any protocol
  reaches it. Piece i holds the disk's bytes from i × the piece size, as
  an ordinary file of the piece's size, made when first written: 16
  blocks, 64 MiB of 4 MiB blocks. A piece never written reads as zeros,
  so a disk takes no space until written. The disk's folder is named by
  a UUID, which is also its NQN,
  `nqn.2014-08.org.nvmexpress:uuid:<uuid>`, and its namespace's id; its
  record (name, volume, size, machines) is in the system database.
- **Pieces are files.** Protection, encryption, the cache, the write log,
  snapshots and moving a volume treat them as they treat any file.
  Pieces keep each commit small whatever the disk's size: a commit
  writes the file's whole list of blocks, about 1 KB for a piece. Writes
  to different pieces take different files' locks. Up to 256 of a
  disk's pieces stay open; past that the least recently used close,
  which commits what they buffer.
- **A write cache.** Writes are buffered as a file's are, and the
  controller says it has a volatile write cache, so Linux sends Flush
  where its file systems need one. Flush, or a write with FUA, makes
  every write before it durable: on the node's own disk, through the
  write log for small ones (ADR-0054), every flush of the disk's pieces
  sharing the log's fsyncs. A host that turns the write cache off has
  each write durable before it is answered.
- **Trimming.** Dataset Management's deallocation and Write Zeroes zero
  the range: whole blocks become holes, which gives back their space.
- **The size** is whole MiB, 1 MiB to 64 TiB, and stays what it was
  made with.
- **The target.** Each disk is an NVM subsystem of one namespace. NVMe/TCP
  1.0 with header and data digests; up to 16 I/O queues of 128 commands,
  1 MiB transfers, 8 KiB of data in a command's capsule, the rest
  through R2T; keep-alive. A discovery controller lists each machine the
  disks it may use. Fused commands, reservations, ANA and namespace
  management are refused.
- **Machines.** A disk lists the machines that may use it: each a host
  NQN, or any, and an address or network. `/0` is refused. A machine not
  listed is refused for good (the status says not to retry).
- **One machine at a time.** While a machine uses a disk, another is told
  the controller is busy. The same machine connecting again replaces its
  own controller. A machine taken off the list, or a disk deleted, is
  disconnected at once: the server watches the control plane's changes.
- **In use.** A disk a machine uses is not deleted; a volume holding disks
  is not deleted; renaming a volume keeps its disks.
- **Locked.** While the node is locked (ADR-0049), or a disk's private
  volume is, machines connecting are told the controller is busy, and
  Linux tries again every 10 seconds. Locking a private volume first
  disconnects the machines using its disks, each disk writing what it
  holds as it closes; afterwards it could not. Linux reconnects, waits,
  and holds the I/O it is given meanwhile, by default for up to 10
  minutes (`ctrl_loss_tmo`). Once the volume opens, it connects and
  carries on.
- **Off unless set.** `TD_NVME_LISTEN` (such as `:4420`) turns it on,
  with discovery on port 8009 of the same host
  (`TD_NVME_DISCOVERY_LISTEN`). `TD_NVME_ADDRESS` is the address
  machines connect to, told by discovery and shown in the connect
  command: behind Docker's port mapping, the node sees only its
  container's. `TD_NVME_PUBLIC_PORT` is the port shown.
- **The Disks page** makes disks, changes their machines and deletes
  them, and shows who uses each and the command that connects to it.

## Consequences

- **The network is the protection.** There is no sign-in and nothing is
  encrypted on the wire. A host NQN is no secret: anyone on a listed
  network who sends a listed one gets the disk. The operations guide
  says to serve disks on a trusted network or VPN only, and to list
  single addresses.
- **One machine.** No two machines share a disk, so cluster file systems
  (GFS2, OCFS2, VMFS) can't use one.
- **What a crash loses** is what the machine had not flushed, as a power
  cut loses from a real disk's cache. Linux reconnects to the restarted
  node by itself.
- **Snapshots** of the volume keep its disks as they were, but nothing
  restores a disk from one yet, nor grows, shrinks or renames a disk.
- **Clients.** Only Linux's client is tested. VMware ESXi's is not
  supported. Linux makes a connection in the network of the process that
  asks, but its reconnects in its own: from a container with a network of
  its own, a disk doesn't come back by itself after an outage (seen on
  Docker Desktop's kernel, 6.6). Machines connect from their own network.
- **Space.** A disk's free space comes back only as the machine trims:
  most Linux file systems do so weekly (`fstrim.timer`), or at once with
  `discard`.

### Measured

The speed bench's fio, on a laptop's Docker Desktop, in one run: a disk
formatted ext4, and an NFS 4.2 mount of a share, both in the bench's
volume; direct I/O, 30 seconds a job. Runs of one build differ by up to
two times on this bench.

| | Disk, ext4 over NVMe/TCP | NFS 4.2 |
| --- | --- | --- |
| Sequential 1 MiB writes | 85.6 MiB/s | 76.2 MiB/s |
| Sequential 1 MiB reads | 1,003 MiB/s | 777 MiB/s |
| Random 4 KiB reads a second | 26,594 | 6,648 |
| Random 70/30: reads a second | 9,636 | 4,865 |
| Random 70/30: writes a second | 4,119 | 2,076 |

- Half the sequential writes took 2.8 ms on the disk, against 19.8 ms
  over NFS; the slowest 1%, 0.56 s against 1.7 s.
- Half the random reads took 1.7 ms on the disk, against 9.5 ms.

## Alternatives

- **iSCSI.** Windows and ESXi connect to it too, but it is a larger
  protocol -- SCSI's commands, sessions and logins -- and Linux's client
  needs a daemon of its own. NVMe/TCP's client is in Linux's kernel.
- **Linux's own target (`nvmet`)** in the NAS's kernel, exporting a file
  on the FUSE mount. It needs a kernel module and root on the NAS host,
  passes every write through FUSE, and can't decide access by the
  control plane's rules.
- **One file per disk.** Each commit would write a list of blocks as long
  as the disk -- 64 GiB is 16,384 blocks -- and one lock would hold every
  writer.
- **TLS and DH-HMAC-CHAP sign-in.** Linux has both, but setting them up
  on a client (keys in the kernel's keyring, `tlshd`) is a project of
  its own. Later, if asked for.
- **Several machines at once,** with reservations: only cluster file
  systems use them, and they need fencing this target can't promise.
