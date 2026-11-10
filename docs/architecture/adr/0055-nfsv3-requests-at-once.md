# ADR-0055: NFSv3 handles a connection's requests at once

**Status:** Accepted — 2026-12-07. Changes the NFSv3 server, the go-nfs
fork in `adapter/nfs/nfsv3` (ADR-0020), and builds on ADR-0054 (logged
small writes).

## Context

The go-nfs fork read a request, handled it, queued its reply, and only
then read the next. A handler read its arguments straight off the
connection, so nothing else could be read meanwhile. A client sends many
requests at once on one connection: Linux's client mounts NFSv3 over one
TCP connection unless told `nconnect`. Each waited for the one before.

With ADR-0054, a stable WRITE waits for the write log's fsync, and
writes waiting at the same time share one. Over NFSv3 none waited at the
same time: each stable write paid for its own fsync. The speed bench's
fio, random 4 KiB, 70% reads, 64 requests outstanding: 192 to 467 writes
a second over NFS 3, short of the 300 aimed for, against 2,255 over NFS
4.1, whose server handles up to 128 of a connection's requests at once.

## Decision

**The NFSv3 server reads each request whole, and handles a connection's
NFS requests at once.**

- **Whole requests.** The connection's reader reads each RPC record --
  at most `maxRequest`, the largest WRITE and its arguments -- into a
  buffer before the request is handled; handlers read their arguments
  from it. Buffers are pooled; handlers copy what they keep.
- **At once, up to 128.** Each NFS request is handled on its own, and
  its reply is sent as it ends; the client matches replies to calls by
  xid, as RPC allows and Linux's own server does. Past 128 being handled
  on a connection, as NFSv4's server does, the connection is not read
  until one ends: TCP holds the client back.
- **The rest in order.** MOUNT, the lock manager and the status monitor
  are still handled one at a time, in the order they came, on the
  reader: a client may send the lock manager a lock and its unlock
  without waiting for either (`NLM_LOCK_MSG`, `NLM_UNLOCK_MSG`).
- **Replies.** A reply not sent within two minutes -- a client that
  stopped reading -- closes the connection, as NFSv4's does. So does any
  failure to send one; the requests waiting to send theirs then end.
- **Shutting down.** The server counts its connections and requests
  being handled (`nfsv3.Server.Track`). Closing the adapter ends them,
  and waits for them before it commits the files still open.
- **WRITE replies carry no attributes from before the write.** They were
  read before the write, outside the file's lock. With a client's writes
  handled at once, they could already hold the client's other writes;
  the client would take those for another client's, and drop what it
  has cached. Linux's own server sends none for WRITE either: it records
  them for SETATTR, CREATE, LINK, RENAME and REMOVE, which the client
  sends one at a time per directory. Without them, the client takes the
  attributes after the write as following from its own.

## Consequences

- A client's synced writes on one connection share the write log's
  fsyncs: in the adapter's test, 64 stable WRITEs sent together took 8 to
  14 fsyncs. Reads no longer wait behind writes on the connection.
- Requests of one connection may end in any order. A client that needs
  one to end before another waits for its reply, as it must with any
  server that handles requests at once.
- Up to 128 requests' buffers per connection: up to 136 MiB when a client
  sends 128 1 MiB WRITEs at once, as NFSv4 allows today.
- The NFS handler was already used at once by NFSv4's requests, and by
  separate NFSv3 connections; nothing in it relied on one connection's
  requests coming one at a time. The fork's own handlers keep their state
  per request.
- A request being handled when its client goes ends with the connection's
  context; the client sends it again on its next connection.

### Measured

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

## Alternatives

- **`nconnect`.** Linux's client can spread a mount over up to 16
  connections. Only clients that ask for it get it, and each connection
  still handles one request at a time.
- **Handling only READ, WRITE and COMMIT at once.** Simpler to argue
  about, but the other NFS procedures need no order either: Linux's own
  server handles them all at once.
- **Taking WRITE's attributes from before under the file's lock.** They
  would be right for the write, but replies still arrive out of order,
  and the client would still find most of them stale.
