package command

import "context"

type localOriginKey struct{}

// WithLocalOrigin marks what runs under ctx as asked for by the local UI of a
// server connected to Winterflow cloud. Without the mark the cloud asked, or
// the agent itself.
func WithLocalOrigin(ctx context.Context) context.Context {
	return context.WithValue(ctx, localOriginKey{}, true)
}

// IsLocalOrigin reports whether the local UI of a connected server asked for
// what runs under ctx.
func IsLocalOrigin(ctx context.Context) bool {
	local, _ := ctx.Value(localOriginKey{}).(bool)
	return local
}
