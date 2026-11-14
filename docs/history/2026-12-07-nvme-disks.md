# 2026-12-07 — Disks over NVMe/TCP

TritonDrive now gives a Linux machine a disk of its own: a block device
the machine formats and mounts, kept in a volume like files, and reached
over NVMe/TCP, whose client is in Linux's kernel. ADR-0056 records the
design.

## What was built

- **Disks in volumes** (`vfs/disks.go`). A disk is a folder of pieces of
  about 64 MiB in its volume's hidden disk area, each made when first
  written, so a disk takes no space until then. Writes are buffered like
  a disk's write cache; a flush, or a write with FUA, makes them durable,
  small ones through the write log. Trimming gives space back. Snapshots
  keep disks.
- **An NVMe/TCP target** (`adapter/nvme`): a subsystem of one namespace a
  disk, up to 16 I/O queues of 128 commands, 1 MiB transfers, header and
  data digests, keep-alive, and a discovery controller on port 8009 that
  lists each machine the disks it may use.
- **The control plane** (`server/disks.go`; the `disks` and
  `disk_machines` tables, migration 13). Each disk lists its machines, by
  NVMe name (or any) and network, and one machine uses it at a time. A
  disk in use isn't deleted, nor a volume holding disks. Renaming a volume
  keeps its disks. Taking a machine off a disk's list disconnects it.
- **Private volumes.** A locked one's disks don't open; machines are told
  to wait, and Linux tries again every 10 seconds. Locking one lets go of
  its disks in use first, so what they hold is written.
- **The API and the Disks page.** Make a disk, change its machines,
  delete it; see which machine uses each, and how to connect.
- **tritond**: `TD_NVME_LISTEN` (off by default), `TD_NVME_DISCOVERY_LISTEN`,
  `TD_NVME_ADDRESS` and `TD_NVME_PUBLIC_PORT`.
- **Tests.** In vfs, the disk's pieces, flushes, zeroing, snapshots and a
  locked volume. In the adapter, a Go host speaking the protocol, and
  Linux's own client in the `disks` service: a file system made, written,
  trimmed and found again. In the server, the rules above. The Disks
  page's tests. On the bench, five scenarios through the client
  container's kernel.

## What was found

- **A locked private volume's disks opened.** A disk's area was reached by
  a lookup that skips the lock check every path makes. A locked volume's
  disk would have connected and then failed every read. Opening, making
  and deleting a disk now check the lock first.
- **Locking a volume in use would have lost its disks' cache.** Once the
  volume is locked, a disk's buffered writes can't be written. Locking now
  lets go of the volume's disks first; their machines reconnect and wait.
- **Behind Docker's port mapping** TritonDrive sees only its container's
  address, and discovery told machines that one. `TD_NVME_ADDRESS` names
  the address to tell them.
- **On the bench, nvme-cli refused the second machine itself.** It allows
  one connection to a disk at an address, whatever the machine's NVMe
  name, even with `--duplicate-connect` (nvme-cli 2.3). The first run of
  the one-machine scenario never reached TritonDrive. The runner now asks
  the kernel directly, through `/dev/nvme-fabrics`, as nvme-cli does.
  Linux also refuses one host id for two NVMe names, so each machine gets
  its own.
- **Linux reconnects from its own network.** On the bench, after
  TritonDrive was killed, Linux tried to reconnect every 10 seconds and
  timed out each time ("failed to connect socket: -110") until it gave up
  after 10 minutes, though TritonDrive was listening. Linux makes the
  first connection in the network of the process that asks -- the client
  container's -- but its reconnects in its own, which doesn't reach the
  bench network (Docker Desktop's kernel, 6.6). The scenarios now connect
  again themselves. A Go test, `nvme.TestLockedVolume`, checks the answer
  that has Linux try again while a volume is locked. Linux reconnecting
  by itself, from a machine's own network, wasn't tried here.

## Measured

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

## Checked

- `make check` passes, and the `disks` service: Linux's own client makes
  a file system on a disk, writes, trims, and finds its files after
  connecting again. The web app's tests and build pass.
- The Disks page in a container of its own: a disk made, a machine of
  `0.0.0.0/0` refused with its reason, machines changed.
- On the bench, through the client container's kernel:
  `TestSmokeNVMeKernel`, `TestSmokeDiskOneMachineAtATime` (TritonDrive
  itself refusing the second machine), `TestSpeedFioNVMeKernel` beside
  `TestSpeedFioNFS42Kernel`, `TestRecoveryDiskFlushedWritesSurviveAKill`
  (64 MiB back after the kill) and `TestRecoveryDiskOnALockedVolume`.
