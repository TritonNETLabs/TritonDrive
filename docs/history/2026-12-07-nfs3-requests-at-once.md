# 2026-12-07 — NFS 3 handles a connection's requests at once

After small synced writes went to the write log (ADR-0054), NFS 4.1 did
2,255 random writes a second on the speed bench and NFS 3 only 192 to
467. NFS 3's server handled one request of a connection at a time, so
its stable writes never shared the log's fsyncs. Now it handles them at
once, as NFS 4.1's does. ADR-0055 records the design.

## What was found

- **One request at a time.** The go-nfs fork read a request's arguments
  straight off the connection while handling it, and only then read the
  next. Linux mounts NFS 3 over one connection, so fio's 64 outstanding
  requests queued behind each other.
- **WRITE's attributes from before.** A WRITE reply gave the file's size
  and time as read before the write, outside the file's lock. With writes
  at once they could hold the client's other writes, which the client
  would take for another client's. Linux's own server sends none for
  WRITE: it records them for SETATTR, CREATE, LINK, RENAME and REMOVE
  only.
- **A reply that could not be sent** stopped the connection's writer and
  left every later request waiting for good. One at a time, that was one
  request; at once, it could be 128.
- Found while testing: the test filesystem's blocks are 192 bytes, so a
  4 KiB write there covers whole blocks and is committed, not logged.
  The adapter's test writes 64 bytes inside each block, as 4 KiB is
  inside a 4 MiB one.

## What was built

- **Whole requests.** The connection's reader reads each record, at most
  1 MiB and 64 KiB, into a pooled buffer before the request is handled.
- **At once, up to 128.** Each NFS request runs on its own and is
  answered as it ends. Past 128 on a connection, it is not read until one
  ends. MOUNT, the lock manager and the status monitor stay one at a
  time, in order.
- **Replies.** A reply not sent within two minutes, or any failure to
  send one, closes the connection and ends the requests waiting.
- **Shutting down.** `nfsv3.Server.Track` counts connections and
  requests; the adapter's `Close` waits for them before committing the
  files still open.
- **WRITE replies** carry no attributes from before the write.
- **Tests:** the fork's first own tests (`nfsv3`): replies as requests
  end, the cap, the lock manager in order, the wait for requests, a
  record too large. In the adapter, 64 stable WRITEs sent together on one
  connection, with and without the write log.

## Measured

The speed bench's fio over NFS 3, on a laptop's Docker Desktop, with the
write log on; runs of the same build differ by up to two times there:

| | Reads a second | Writes a second |
| --- | --- | --- |
| Random 70/30, one request at a time (7 runs) | 442 to 1,083 | 192 to 467 |
| Random 70/30, at once (3 runs) | 3,897 to 4,186 | 1,659 to 1,786 |
| Random 70/30, NFS 4.1, for comparison | 5,290 | 2,255 |
| Random reads alone, at once (3 runs) | 5,182 to 5,597 | |

- Sequential 1 MiB writes kept their speed: 75 to 108 MiB/s, against 79
  to 100. Half of them took 12 to 15 ms, against 24 to 32. The slowest 1%
  took longer: 1.25 to 1.6 s, against 0.44 to 0.69. fio keeps four
  writes going, and a stall storing a block now holds all four at once.
- 10,000 small files written over NFS 3, back to back on one machine:
  49.7 files a second, against 48.5 on the build before.

## Checked

- `make check` passes, and the `shares` service: Linux's own NFS 3 and
  NFS 4 clients, Samba and FUSE.
- In the adapter's test, the 64 stable WRITEs of one connection took 8
  to 14 fsyncs of the write log, in three runs.
- On the bench: the speed scenarios over NFS 3 (fio three times, a large
  file, small files, reading again), the crash scenario
  (`TestRecoverySyncedSmallWritesSurviveAKill`, every write taken back
  and checked), and the smoke suite.
