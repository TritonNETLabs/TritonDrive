// Package observability measures a node (ADR-0017): Prometheus metrics and
// the speed figures the web application shows.
//
// Metrics is one node's instruments, with its own registry. Wrappers measure
// each storage account's driver (Backend), the three stores (Namespace,
// Placements, System), share traffic (Shares) and the API (API); the pool's
// block traffic is recorded with ObservePool. A Tracker keeps each account's
// recent speed in one-minute buckets: transfer speed is the bytes of data
// requests over the time they took, and response time comes from small
// requests. Protect guards /metrics with a bearer token.
//
// The metrics that matter most reveal silent degradation: degraded blocks
// and the repair queue, scrubs, the cache's hit ratio and dirty bytes, and
// each account's speed, errors and throttling. A system that has quietly
// lost its redundancy margin looks completely healthy from the outside.
package observability
