// Package observability wires structured logging, metrics and tracing.
//
// Use log/slog from the standard library and prometheus/client_golang.
//
// The metrics that matter are the ones that reveal silent degradation: shards
// missing per profile, repair queue depth and age, scrub progress, cache hit
// ratio and dirty-set size, and per-backend error and throttle rates. A system
// that has quietly lost its redundancy margin looks completely healthy from
// the outside.
package observability
