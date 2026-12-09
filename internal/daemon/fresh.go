package daemon

import "context"

type freshContextKey struct{}

// WithFresh requests a code-lane sync before a symbol query. It is transport
// policy, so the public kit's symbol query schema does not need to change.
func WithFresh(ctx context.Context, fresh bool) context.Context {
	return context.WithValue(ctx, freshContextKey{}, fresh)
}
func Fresh(ctx context.Context) bool { fresh, _ := ctx.Value(freshContextKey{}).(bool); return fresh }
