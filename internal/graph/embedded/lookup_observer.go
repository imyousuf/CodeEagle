package embedded

import "context"

type lookupObserverKey struct{}

// WithLookupObserver records graph-node reads by physical scope. It is used by
// regression guards; there is no global state or observer on ordinary requests.
func WithLookupObserver(ctx context.Context, observe func(scope string)) context.Context {
	return context.WithValue(ctx, lookupObserverKey{}, observe)
}
func observeLookup(ctx context.Context, scope string) {
	if f, ok := ctx.Value(lookupObserverKey{}).(func(string)); ok {
		f(scope)
	}
}
