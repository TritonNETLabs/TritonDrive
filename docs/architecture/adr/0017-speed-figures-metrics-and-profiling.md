# ADR-0017: Speed figures, Prometheus metrics and profiling

**Status:** Accepted — 2026-11-27

## Context

Speed is the feature that matters most in a file system, and in TritonDrive
it is set mostly by the storage accounts underneath: a local disk answers in
a millisecond, a cloud bucket in tens, and each provider has its own
bandwidth and request limits. Nobody could see any of that. There were no
metrics (`observability` was an empty package), no way to profile a running
node, and nothing in the web application said how fast an account was.

We want:

- people to see how fast each account is, in the web application, so they
  know which storage slows the pool down;
- Prometheus to collect the same figures, with the node's health and
  traffic around them;
- to profile a running node, to find what to make faster next.

## Decision

**Measure every request to an account, where it leaves the node.** Layer 1
opens each account's driver through a hook (`stack.Config.WrapBackend`); the
server wraps the driver with `observability.Metrics.Backend`, inside the
retry wrapper, so every attempt is seen, throttled ones included. Each
request updates Prometheus counters and histograms and the account's speed
tracker. The namespace, placement and system stores are wrapped the same way
(`vfs.Options.WrapMeta`, `stack.Config.WrapPlacements`, the server's system
store) to time database operations, and the pool's block reads and writes,
cache hits included, are measured where the file layer calls Layer 1.

**Speed is bytes over the time the requests took, not bytes per second of
the clock.** A quiet account moving 4 MiB a minute at 50 MiB/s is fast; its
throughput is low only because nobody asked for more. The tracker keeps 60
one-minute buckets per account. Data requests (reads and writes of at least
64 KiB, which block traffic always is) add their bytes and durations, giving
download and upload speed; smaller requests (stats, deletes, small reads)
fill a latency histogram, giving the median and 95th percentile response
time. Listings are left out: their time depends on how much they list.
Failures and throttling are counted, not timed. Windows of 5 and 60 minutes
and a per-minute history are computed on demand.

**Speeds are shown per account and for the pool.** Accounts are what
differ, so each account's card shows its download and upload speed,
response time, a one-hour sparkline, failures and throttling, and its latest
speed test; the pool page adds a speed column to its members. The pool's own
figures (block reads and writes as the file layer sees them, cache included)
show what people's reads and writes actually get, and the overview shows
those with each member's speed in short. Volumes and shares are not shown
separately: every volume spreads its blocks over the same accounts, so its
speed is the pool's, and a share is a protocol view of a volume. Shares are
counted for Prometheus instead (requests by outcome, bytes in and out).

**A speed test measures an idle account on demand.** Traffic figures need
traffic; an account that is not in the pool, or a quiet pool, has none. An
administrator's speed test uploads two block-sized (4 MiB) objects under
`td/speedtest/`, downloads them, times five small requests, and deletes
them. One test runs per account at a time. The result is stored as a
setting, so it survives restarts, and is exported to Prometheus; deleting
the account forgets it. It costs about ten requests and 8 MiB each way,
which can be billed egress on a cloud provider, so it never runs on its own.

**Prometheus scrapes `/metrics` with a token.** On the main port, `/metrics`
answers only with `Authorization: Bearer <TD_METRICS_TOKEN>` (at least 16
characters, or from `TD_METRICS_TOKEN_FILE`), compared in constant time;
without a configured token it is off (404). The figures include account and
share names, which are worth keeping private. Each node has its own registry
(`observability.New`), so tests and multiple servers in one process do not
collide. Labels are bounded: account names, share names only once a request
has found its share, and API routes by their pattern (`GET
/api/files/{volume}`), never raw paths. The pool's state (blocks, degraded
blocks, repair queue, per-account bytes and room, cache, volumes) is read
when Prometheus scrapes and cached for 15 seconds, since Layer 1's status
sums the placement database.

**Profiling is on a separate address.** `TD_DEBUG_LISTEN` (for example
`127.0.0.1:6060`) serves Go's `pprof` endpoints and the metrics without
sign-in, and turns on mutex and blocking profiles while it runs. It is off
by default and meant for loopback or a private network only.

## Consequences

- Each account request costs a few counter updates, one histogram
  observation and a short per-account lock: nothing next to a network round
  trip. The tracker's memory is fixed (60 buckets per account).
- Figures are per node and start afresh when the node restarts; only speed
  tests are kept. Long-term history is Prometheus's job.
- A speed test measures one moment from this node's network; a cloud
  account's speed varies through the day, so traffic figures are preferred
  whenever there is traffic, and the source of each figure is shown.
- The metrics endpoint is a second credential to look after; a proxy in
  front of TritonDrive can also restrict `/metrics` to the Prometheus host.
- Not done: tracing, per-file or per-user speeds, shipped dashboards and
  alert rules (the operations guide gives examples).
