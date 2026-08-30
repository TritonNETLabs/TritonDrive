package backend

import "context"

// Upkeep is traffic TritonDrive makes on its own -- repair, scrub, drain,
// rebalance, compaction, metadata snapshots, speed tests -- rather than to
// read or write a file. The daemon counts it apart in each account's daily
// traffic, and rebalancing budgets it against the account's daily limits
// (ADR-0037).

type upkeepKey struct{}

// WithUpkeep marks the requests made with ctx as upkeep.
func WithUpkeep(ctx context.Context) context.Context {
	if IsUpkeep(ctx) {
		return ctx
	}
	return context.WithValue(ctx, upkeepKey{}, true)
}

// IsUpkeep reports whether ctx was marked by WithUpkeep.
func IsUpkeep(ctx context.Context) bool {
	v, _ := ctx.Value(upkeepKey{}).(bool)
	return v
}
