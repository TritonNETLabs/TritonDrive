package blockstore

import "context"

type profileKey struct{}

// WithProfile returns a context that asks Layer 1 to store new blocks under
// the named durability profile.
//
// The profile travels with the request rather than through the BlockStore
// interface because only Put of a new block uses it: reads find the profile in
// the block's placement record, and Put of a block that already exists keeps
// the profile it was first stored with. Without a profile in the context, the
// store's default profile applies.
func WithProfile(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, profileKey{}, name)
}

// ProfileFrom returns the profile set by WithProfile, if any.
func ProfileFrom(ctx context.Context) (string, bool) {
	name, ok := ctx.Value(profileKey{}).(string)
	return name, ok && name != ""
}
